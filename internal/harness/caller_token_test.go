package harness

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

const fixtureCallerKey = "test-only-heimdall-signing-key-12345"

func TestCallerToken(t *testing.T) {
	t.Setenv(callerTokenKeyEnv, fixtureCallerKey)
	now := time.Unix(1_800_000_000, 0)
	caller := core.SlackPrincipal(" TEST-EMPLOYEE@MELLANNI.COM ", "T1234", "")
	caller.SlackUserID = "U1234"
	spec := Spec{Caller: Caller{Role: core.RoleEmployee, Principal: caller}}
	for _, timeout := range []time.Duration{0, 24 * time.Minute, time.Hour} {
		spec.Timeout = timeout
		token := employeeMCPAccess(spec, now)[0].Token
		parts := strings.Split(token, ".")
		if len(parts) != 3 || parts[0] != "hw1" {
			t.Fatal("invalid bearer format")
		}
		base64url := base64.RawURLEncoding
		mac := hmac.New(sha256.New, []byte(fixtureCallerKey))
		mac.Write([]byte(strings.Join(parts[:2], ".")))
		if parts[2] != base64url.EncodeToString(mac.Sum(nil)) {
			t.Fatal("invalid bearer signature")
		}
		body, err := base64url.DecodeString(parts[1])
		if err != nil {
			t.Fatal(err)
		}
		var claims struct {
			Audience string `json:"aud"`
			CallerID string `json:"sub"`
			Email    string `json:"email"`
			IssuedAt int64  `json:"iat"`
			Expiry   int64  `json:"exp"`
		}
		if err := json.Unmarshal(body, &claims); err != nil {
			t.Fatal(err)
		}
		if claims.Audience != "mellanni-mcp" || claims.CallerID != caller.SlackUserID || claims.Email != caller.Email || claims.IssuedAt != now.Unix() ||
			claims.Expiry != now.Add(employeeRunLimit(timeout)+time.Minute).Unix() {
			t.Fatalf("unexpected claims %+v", claims)
		}
		if employeeMCPAccess(spec, now)[0].Token == token {
			t.Fatal("bearer reused across turns")
		}
	}
	for _, principal := range []core.Principal{
		{Platform: core.PlatformTelegram, ID: "1234"},
		core.SlackPrincipal(caller.Email, caller.Team, ""),
		{Platform: core.PlatformSlack, ID: caller.ID, Email: caller.Email, SlackUserID: caller.SlackUserID},
	} {
		spec.Caller.Principal = principal
		if len(employeeMCPAccess(spec, now)) != 0 {
			t.Fatal("unsigned identity received a token")
		}
	}
	spec.Caller.Principal = caller
	t.Setenv(callerTokenKeyEnv, "short")
	if len(employeeMCPAccess(spec, now)) != 0 {
		t.Fatal("short key accepted")
	}
	for _, role := range []core.Role{core.RoleOwner, core.RoleEmployee} {
		c := Caller{Role: role, Principal: caller, Conv: core.ConvKey{Interface: "slack", Chat: "C1234"}}
		env, err := WithIdentity([]string{callerTokenKeyEnv + "=" + fixtureCallerKey}, c)
		if err != nil || envValue(env, callerTokenKeyEnv) != "" {
			t.Fatal("signing key reached child environment")
		}
	}
}

func TestEmployeeLiveAndScheduledNativeBearer(t *testing.T) {
	t.Setenv(callerTokenKeyEnv, fixtureCallerKey)
	_, _, launch := leaseFixture(t)
	prepare := prepareEmployeeTurn
	var expected core.Principal
	var seenToken string
	prepareEmployeeTurn = func(ctx context.Context, spec Spec, env []string, servers []employeeServer) ([]string, []string, string, func(), error) {
		if len(servers) != 1 || servers[0].Name != "mellanni" || servers[0].URL != mellanniMCPURL {
			t.Fatal("employee launch did not provision Mellanni")
		}
		token := servers[0].Token
		if token == seenToken {
			t.Fatal("employee bearer reused")
		}
		seenToken = token
		body, err := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[1])
		if err != nil {
			t.Fatal(err)
		}
		var claims map[string]any
		if json.Unmarshal(body, &claims) != nil || claims["sub"] != expected.SlackUserID || claims["email"] != expected.Email {
			t.Fatal("wrong caller in native MCP bearer")
		}
		if envValue(env, "MCP_OAUTH_DIR") != "" || envValue(env, callerTokenKeyEnv) != "" {
			t.Fatal("OAuth store or signing key reached employee launch")
		}
		env, args, dir, clean, err := prepare(ctx, spec, env, servers)
		if err != nil {
			return env, args, dir, clean, err
		}
		switch spec.Harness {
		case "claude", "omp":
			if err := writeEmployeeJSON(dir, "mcp.json", mcpCatalog(servers, "http"), spec.Launch); err != nil {
				clean()
				t.Fatal(err)
			}
			assertMCPHeader(t, []byte(readJSONFile(t, filepath.Join(dir, "mcp.json"))), token)
		case "pi":
			raw, err := json.Marshal(employeePiMCP(servers))
			if err != nil {
				clean()
				t.Fatal(err)
			}
			assertMCPHeader(t, raw, token)
		case "codex":
			args, err := employeeCodexMCPArgs(ctx, spec.Launch, servers)
			if err != nil || !strings.Contains(strings.Join(args, " "), `bearer_token_env_var="EMPLOYEE_MCP_TOKEN_MELLANNI"`) {
				clean()
				t.Fatal("missing Codex native bearer reference", err)
			}
			// The real codexLease's export and access-only files are covered
			// by TestCodexLeaseAccessOnly.
		}
		return env, args, dir, clean, nil
	}
	for _, engine := range []string{"claude", "omp", "codex", "pi"} {
		for _, run := range []struct {
			name, id string
		}{
			{"live", "U1234"},
			{"scheduled", "U5678"},
		} {
			t.Run(engine+"/"+run.name, func(t *testing.T) {
				expected = core.SlackPrincipal("fixture-"+run.name+"@mellanni.com", "T1234", "")
				expected.SlackUserID = run.id
				l := launch(engine)
				spec := Spec{
					Harness: engine, Launch: l, Prompt: "synthetic", Session: Session{ID: NewSessionID(engine)},
					Caller: Caller{Role: core.RoleEmployee, Principal: expected, Conv: core.ConvKey{Interface: "slack", Chat: "C1234"}},
				}
				if run.name == "scheduled" {
					spec.ScheduledJob, spec.ScheduledRun = "jfixture", 1
				}
				r, err := Start(context.Background(), spec)
				if err != nil {
					t.Fatal(err)
				}
				if result := r.Result(); result.Answer == "" || result.Failure != "" {
					t.Fatal("fake employee turn failed", result)
				}
				<-r.Exited()
			})
		}
	}
}

func assertMCPHeader(t *testing.T, raw []byte, token string) {
	t.Helper()
	var cfg struct {
		MCPServers map[string]struct {
			Headers map[string]string
		} `json:"mcpServers"`
	}
	if json.Unmarshal(raw, &cfg) != nil || len(cfg.MCPServers) != 1 || cfg.MCPServers["mellanni"].Headers["Authorization"] != "Bearer "+token {
		t.Fatal("wrong native MCP header")
	}
}
