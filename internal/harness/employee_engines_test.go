package harness

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

var engineServers = []employeeServer{{Name: "mellanni", URL: "https://mcp.bezosapp.uk/mcp", Token: "CALLER_ACCESS_M"}, {Name: "linear", URL: "https://mcp.linear.app/mcp", Token: "CALLER_ACCESS_L"}}

// MEL-846: every non-Pi engine exposes the caller's own approved business
// MCP and nothing owner-only; tokens never appear on argv.
func TestEmployeeEnginesExposeCallerMCP(t *testing.T) {
	l := Launch{Home: "/home/employee", Dir: "/home/employee/turn"}
	lease := "/home/employee/.heimdall/turn-agents/x-1"
	for _, name := range []string{"claude", "codex", "omp"} {
		args, err := employeeArgs(name, l, engineServers, lease)
		if err != nil {
			t.Fatal(name, err)
		}
		got := strings.Join(args, "|")
		if strings.Contains(got, "CALLER_ACCESS") {
			t.Fatalf("%s token on argv", name)
		}
		switch name {
		case "claude":
			for _, want := range []string{"--strict-mcp-config", "--mcp-config|" + lease + "/mcp.json", "mcp__t3", "mcp__memento", "mcp__slack", "mcp__workspace"} {
				if !strings.Contains(got, want) {
					t.Errorf("claude missing %s: %s", want, got)
				}
			}
			if strings.Contains(got, "mcp__*") {
				t.Error("claude still denies approved MCP")
			}
		case "codex":
			for _, want := range []string{`cli_auth_credentials_store="file"`, "--disable|apps", "--disable|plugins", "--disable|tool_suggest", "--disable|remote_plugin", strconvQuote(filepath.Dir(lease)) + `="deny"`} {
				if !strings.Contains(got, want) {
					t.Errorf("codex missing %s", want)
				}
			}
			if strings.Contains(got, "mcp_servers") {
				t.Error("codex emits a second mcp_servers table")
			}
		case "omp":
			// OMP 19.2.1 refuses these at start ("unknown flags"), and
			// --no-tools refuses the -e guards.
			for _, gone := range []string{"--no-mcp", "--exclude-tools", "--no-approve", "--no-tools"} {
				if slices.Contains(args, gone) {
					t.Errorf("omp passes removed flag %s", gone)
				}
			}
			for _, want := range []string{"--no-extensions|", "--extension|/opt/assistant/pi/extensions/privileged-tool-guard.ts", "--extension|/opt/assistant/pi/extensions/admin-lifecycle-guard.ts", "--extension|/opt/assistant/heimdall/employee-guard.ts", "--tools|read"} {
				if !strings.Contains(got, want) {
					t.Errorf("omp missing %s", want)
				}
			}
		}
		// Nothing approved and connected: MCP stays fully off.
		args, _ = employeeArgs(name, l, nil, lease)
		got = strings.Join(args, "|")
		// OMP: no lease mcp.json is written (TestOMPLeaseAccessOnly), so its
		// arguments are the same with or without servers.
		if name == "claude" && (!strings.Contains(got, "mcp__*") || !strings.Contains(got, `{"mcpServers":{}}`)) {
			t.Errorf("%s without servers keeps MCP: %s", name, got)
		}
	}
}

func strconvQuote(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestEmployeeCodexMCPTable(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "codex")
	os.WriteFile(bin, []byte("#!/bin/sh\necho '[{\"name\":\"t3\"},{\"name\":\"mellanni\"},{\"name\":\"ambient.owner\"}]'\n"), 0700)
	args, err := employeeCodexMCPArgs(context.Background(), Launch{Path: bin, Dir: dir}, engineServers[:1])
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(args, " ")
	for _, want := range []string{`"mellanni"={enabled=true,url="https://mcp.bezosapp.uk/mcp",bearer_token_env_var="EMPLOYEE_MCP_TOKEN_MELLANNI"}`, `"t3"={enabled=false}`, `"ambient.owner"={enabled=false}`, `"memento"={enabled=false,url="https://disabled.invalid/mcp"}`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	if strings.Count(got, "mcp_servers=") != 1 || strings.Count(got, `"mellanni"=`) != 1 || strings.Contains(got, "CALLER_ACCESS") {
		t.Fatal(got)
	}
}

// The caller's MCP bearer tokens never reach Codex shell-tool children.
func TestCodexShellExcludesMCPTokens(t *testing.T) {
	args, err := employeeArgs("codex", Launch{Home: t.TempDir(), Dir: t.TempDir()}, engineServers, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, `shell_environment_policy.exclude=["EMPLOYEE_MCP_TOKEN_*"]`) {
		t.Fatal("no shell environment exclusion", args)
	}
	for _, s := range engineServers {
		if !strings.HasPrefix(codexTokenEnv(s.Name), codexTokenPrefix) {
			t.Fatal("token variable outside the excluded prefix", codexTokenEnv(s.Name))
		}
	}
}

func TestApprovedMCPTool(t *testing.T) {
	t.Setenv("HEIMDALL_EMPLOYEE_MCP", `["mellanni"]`)
	for tool, want := range map[string]bool{"mcp__mellanni__search": true, "mcp__mellanni__": false, "mcp__linear__list": false, "mcp__t3__launch": false, "mcp__mellannix__a": false, "mcp__memento__recall": false,
		// A server that merely shares the approved prefix is not approved.
		"mcp__mellanni_x__search": false, "mellanni__search": false} {
		if approvedMCPTool(tool, "__") != want {
			t.Errorf("%s: want %t", tool, want)
		}
	}
	if !approvedMCPTool("mcp__mellanni_search", "_") {
		t.Error("omp naming")
	}
	t.Setenv("HEIMDALL_EMPLOYEE_MCP", `["t3","memento"]`) // never approvable
	if approvedMCPTool("mcp__t3__launch", "__") || approvedMCPTool("mcp__memento__recall", "__") {
		t.Fatal("owner server admitted")
	}
	t.Setenv("HEIMDALL_EMPLOYEE_MCP", `not json`)
	if approvedMCPTool("mcp__mellanni__search", "__") {
		t.Fatal("malformed list admitted")
	}
	// The Claude hook admits approved MCP, still denies everything else.
	t.Setenv("HEIMDALL_EMPLOYEE_MCP", `["mellanni"]`)
	for tool, want := range map[string]string{"mcp__mellanni__search": "allow", "mcp__claude_ai_Gmail__send": "deny", "mcp__t3__launch": "deny", "Bash": "deny"} {
		var out bytes.Buffer
		EmployeeGuard(strings.NewReader(`{"tool_name":"`+tool+`","tool_input":{}}`), &out)
		if !strings.Contains(out.String(), `"permissionDecision":"`+want+`"`) {
			t.Errorf("%s: %s", tool, out.String())
		}
	}
}

func TestEmployeeEnvDisablesConnectors(t *testing.T) {
	env := employeeEnv([]string{"MEMENTO_PROCESSING=0"}, Caller{Role: core.RoleEmployee}, engineServers[:1])
	if envValue(env, "ENABLE_CLAUDEAI_MCP_SERVERS") != "false" || envValue(env, "HEIMDALL_EMPLOYEE_MCP") != `["mellanni"]` || envValue(env, "MEMENTO_PROCESSING") != "1" {
		t.Fatal(env)
	}
}

// leaseLaunch is an employee launch under the test's own uid, so the lease
// code's chown/ownership checks run for real without root.
func leaseLaunch(t *testing.T) (Launch, string) {
	t.Helper()
	home := t.TempDir()
	owner := t.TempDir()
	old := ownerHome
	ownerHome = owner
	t.Cleanup(func() { ownerHome = old })
	l := Launch{Home: home, Dir: filepath.Join(home, ".local", "state", "heimdall", "turns", "t1"), Cred: &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid()), NoSetGroups: true}}
	os.MkdirAll(l.Dir, 0700)
	dir := filepath.Join(home, "lease")
	os.Mkdir(dir, 0700)
	return l, dir
}

func readJSONFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Lstat(path); st.Mode().Perm() != 0600 {
		t.Fatalf("%s mode %v", path, st.Mode())
	}
	return string(raw)
}

func TestClaudeLeaseAccessOnly(t *testing.T) {
	l, dir := leaseLaunch(t)
	now := time.Now()
	os.MkdirAll(filepath.Join(ownerHome, ".claude"), 0700)
	cred, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{"accessToken": "OWNER_ACCESS", "refreshToken": "OWNER_REFRESH", "expiresAt": now.Add(2 * time.Hour).UnixMilli(), "scopes": []string{"user:inference"}}})
	os.WriteFile(filepath.Join(ownerHome, ".claude", ".credentials.json"), cred, 0600)
	sess := Session{ID: "0b3c9e1a-1111-2222-3333-444455556666", Resume: true}
	env, err := claudeLease(dir, l, sess, nil, engineServers, now)
	if err != nil {
		t.Fatal(err)
	}
	got := readJSONFile(t, filepath.Join(dir, ".credentials.json"))
	if strings.Contains(got, "OWNER_REFRESH") || !strings.Contains(got, "OWNER_ACCESS") {
		t.Fatal("lease carries renewal material", got)
	}
	mcp := readJSONFile(t, filepath.Join(dir, "mcp.json"))
	if !strings.Contains(mcp, "Bearer CALLER_ACCESS_M") || !strings.Contains(mcp, "https://mcp.linear.app/mcp") || strings.Contains(mcp, "t3") {
		t.Fatal(mcp)
	}
	if envValue(env, "CLAUDE_CONFIG_DIR") != dir || envValue(env, "ENABLE_CLAUDEAI_MCP_SERVERS") != "false" {
		t.Fatal(env)
	}
	if target, _ := os.Readlink(filepath.Join(dir, "CLAUDE.md")); target != SharedRoot+"/AGENTS.md" {
		t.Fatal(target)
	}
	// No owner settings, hooks, plugins or skills: every lease entry is a
	// fresh file or a link outside the owner's home.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if target, err := os.Readlink(p); err == nil && strings.HasPrefix(target, ownerHome) {
			t.Fatal("lease links into the owner home", e.Name(), target)
		}
		if e.Name() == "settings.json" || e.Name() == "plugins" || e.Name() == "hooks" {
			t.Fatal("owner-style config in lease", e.Name())
		}
	}
	if target, _ := os.Readlink(filepath.Join(dir, "skills")); target != SharedRoot+"/skills" {
		t.Fatal("skills link", target)
	}
	link := filepath.Join(dir, "projects", claudeProjectSlug(l.Dir))
	if target, _ := os.Readlink(link); target != filepath.Join(l.Home, ".claude", "heimdall-sessions", sess.ID) {
		t.Fatal("session store link", target)
	}
	// An owner token that could expire mid-turn is never leased.
	cred, _ = json.Marshal(map[string]any{"claudeAiOauth": map[string]any{"accessToken": "OWNER_ACCESS", "expiresAt": now.Add(10 * time.Minute).UnixMilli()}})
	os.WriteFile(filepath.Join(ownerHome, ".claude", ".credentials.json"), cred, 0600)
	if _, err = claudeLease(t.TempDir(), l, Session{}, nil, nil, now); err == nil {
		t.Fatal("near-expiry owner token leased")
	}
}

func fakeJWT(exp time.Time) string {
	claims, _ := json.Marshal(map[string]any{"exp": exp.Unix()})
	return "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
}

func TestCodexLeaseAccessOnly(t *testing.T) {
	l, dir := leaseLaunch(t)
	now := time.Now()
	os.MkdirAll(filepath.Join(ownerHome, ".codex"), 0700)
	auth, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]any{"id_token": fakeJWT(now.Add(time.Hour)), "access_token": fakeJWT(now.Add(2 * time.Hour)), "refresh_token": "OWNER_REFRESH", "account_id": "acct"}})
	os.WriteFile(filepath.Join(ownerHome, ".codex", "auth.json"), auth, 0600)
	env, err := codexLease(dir, l, nil, engineServers[:1], now)
	if err != nil {
		t.Fatal(err)
	}
	got := readJSONFile(t, filepath.Join(dir, "auth.json"))
	if strings.Contains(got, "OWNER_REFRESH") || !strings.Contains(got, `"refresh_token":""`) {
		t.Fatal(got)
	}
	if envValue(env, "CODEX_HOME") != dir || envValue(env, "EMPLOYEE_MCP_TOKEN_MELLANNI") != "CALLER_ACCESS_M" || envValue(env, "EMPLOYEE_MCP_TOKEN_LINEAR") != "" {
		t.Fatal(env)
	}
	if target, _ := os.Readlink(filepath.Join(dir, "sessions")); target != filepath.Join(l.Home, ".codex", "sessions") {
		t.Fatal(target)
	}
	auth, _ = json.Marshal(map[string]any{"tokens": map[string]any{"id_token": "x", "access_token": fakeJWT(now.Add(5 * time.Minute))}})
	os.WriteFile(filepath.Join(ownerHome, ".codex", "auth.json"), auth, 0600)
	if _, err = codexLease(t.TempDir(), l, nil, nil, now); err == nil {
		t.Fatal("near-expiry owner token leased")
	}
}

func TestOMPLeaseAccessOnly(t *testing.T) {
	l, dir := leaseLaunch(t)
	now := time.Now()
	agent := filepath.Join(ownerHome, ".pi", "agent")
	os.MkdirAll(agent, 0700)
	raw, _ := json.Marshal(map[string]employeeAccess{"openai-codex": {Type: "oauth", Access: "OWNER_ACCESS", Refresh: "OWNER_REFRESH", Expires: now.Add(time.Hour).UnixMilli(), AccountID: "acct"}})
	os.WriteFile(filepath.Join(agent, "auth.json"), raw, 0600)
	os.WriteFile(filepath.Join(agent, "settings.json"), []byte(`{"defaultProvider":"openai-codex","defaultModel":"fixture"}`), 0600)
	// A stand-in for `omp config list`, which creates OMP's own schema.
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE auth_credentials (id INTEGER PRIMARY KEY AUTOINCREMENT, provider TEXT NOT NULL, credential_type TEXT NOT NULL, data TEXT NOT NULL)")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	l.Path = filepath.Join(t.TempDir(), "omp")
	os.WriteFile(l.Path, []byte("#!/bin/sh\n[ \"$1 $2\" = \"config list\" ] && [ -n \"$PI_CODING_AGENT_DIR\" ]\n"), 0700)
	env, args, err := ompLease(context.Background(), dir, l, nil, engineServers[:1], now)
	if err != nil {
		t.Fatal(err)
	}
	if envValue(env, "PI_CODING_AGENT_DIR") != dir || strings.Join(args, " ") != "--model openai-codex/fixture" {
		t.Fatal(env, args)
	}
	db, _ = sql.Open("sqlite", "file:"+filepath.Join(dir, "agent.db"))
	var data string
	db.QueryRow("SELECT data FROM auth_credentials WHERE provider='openai-codex'").Scan(&data)
	db.Close()
	if !strings.Contains(data, "OWNER_ACCESS") || strings.Contains(data, "OWNER_REFRESH") || !strings.Contains(data, `"refresh":""`) {
		t.Fatal(data)
	}
	if mcp := readJSONFile(t, filepath.Join(dir, "mcp.json")); !strings.Contains(mcp, "Bearer CALLER_ACCESS_M") {
		t.Fatal(mcp)
	}
	// MCP discovery is pinned to the lease's mcp.json.
	var cfg struct {
		Disabled []string `json:"disabledProviders"`
		MCP      struct {
			Project *bool `json:"enableProjectConfig"`
		} `json:"mcp"`
		Dev struct {
			AutoQA *bool `json:"autoqa"`
		} `json:"dev"`
		Tools struct {
			Restricted []string `json:"restrictedFolders"`
		} `json:"tools"`
	}
	if json.Unmarshal([]byte(readJSONFile(t, filepath.Join(dir, "config.yml"))), &cfg) != nil || cfg.MCP.Project == nil || *cfg.MCP.Project {
		t.Fatal("OMP project MCP config not disabled")
	}
	// report_issue posts to OMP's own service: off.
	if cfg.Dev.AutoQA == nil || *cfg.Dev.AutoQA {
		t.Fatal("OMP dev.autoqa not disabled")
	}
	// A guard that fails to load leaves OMP running (19.2.1): reads of
	// leases, native configs, transcripts and the owner home still ask,
	// which ends the turn as needs human.
	want := []string{ownerHome, "/root"}
	for _, d := range append(slices.Clone(employeeLeaseParents), employeeHomeDenied...) {
		want = append(want, filepath.Join(l.Home, d))
	}
	for _, w := range want {
		covered := slices.ContainsFunc(cfg.Tools.Restricted, func(r string) bool { return w == r || strings.HasPrefix(w, r+"/") })
		if !covered {
			t.Fatalf("OMP restrictedFolders does not cover %s: %v", w, cfg.Tools.Restricted)
		}
	}
	// The caller's own turn directory stays readable without approval.
	if slices.ContainsFunc(cfg.Tools.Restricted, func(r string) bool { return l.Dir == r || strings.HasPrefix(l.Dir, r+"/") }) {
		t.Fatal("OMP turn directory restricted")
	}
	for _, p := range []string{"claude", "codex", "cursor", "gemini", "mcp-json", "vscode", "windsurf", "opencode", "claude-plugins"} {
		if !slices.Contains(cfg.Disabled, p) {
			t.Fatal("OMP MCP discovery provider left on:", p)
		}
	}
	// A planted agent.db symlink is refused.
	dir2 := filepath.Join(l.Home, "lease2")
	os.Mkdir(dir2, 0700)
	os.Symlink(filepath.Join(ownerHome, ".pi", "agent", "auth.json"), filepath.Join(dir2, "agent.db"))
	if _, _, err = ompLease(context.Background(), dir2, l, nil, nil, now); err == nil {
		t.Fatal("symlinked agent.db accepted")
	}
}

func TestEmployeeRuntimePreflight(t *testing.T) {
	root := t.TempDir()
	os.Chmod(filepath.Dir(root), 0755)
	os.Chmod(root, 0755)
	bin := filepath.Join(root, "engine")
	os.WriteFile(bin, []byte("#!/bin/sh\n"), 0755)
	if err := employeeRuntimePreflight("claude", bin); err != nil {
		t.Fatal(err)
	}
	// A harness upgrade that leaves its install 0700 (the 2026-11-26 Pi case).
	hidden := filepath.Join(root, "pkg")
	os.Mkdir(hidden, 0700)
	os.WriteFile(filepath.Join(hidden, "engine"), []byte("#!/bin/sh\n"), 0755)
	err := employeeRuntimePreflight("omp", filepath.Join(hidden, "engine"))
	if err == nil || !strings.Contains(err.Error(), hidden) || !strings.Contains(err.Error(), "employee-layout.sh install") {
		t.Fatal(err)
	}
	os.Chmod(bin, 0700)
	if err := employeeRuntimePreflight("claude", bin); err == nil {
		t.Fatal("owner-only binary accepted")
	}
}

func TestLeasedEmployeesAreNeverWarm(t *testing.T) {
	cred := &syscall.Credential{Uid: 997, Gid: 997}
	for _, tc := range []struct {
		name string
		role core.Role
		cred *syscall.Credential
		warm bool
	}{{"omp", core.RoleEmployee, cred, false}, {"claude", core.RoleEmployee, cred, false}, {"codex", core.RoleEmployee, cred, false}, {"pi", core.RoleEmployee, nil, false}, {"claude", core.RoleOwner, cred, true}, {"claude", core.RoleEmployee, nil, true}, {"agy", core.RoleOwner, nil, false}} {
		if got := warmable(Spec{Harness: tc.name, Caller: Caller{Role: tc.role}, Launch: Launch{Cred: tc.cred}}); got != tc.warm {
			t.Errorf("%+v: warm=%t", tc, got)
		}
	}
}

// The generated employee OMP launch starts on the installed binary: OMP
// 19.2.1 refused the old flags with "unknown flags" in every employee turn,
// while `--help` accepted them. Opt-in: HEIMDALL_TEST_OMP=<omp binary>.
func TestNativeEmployeeOMPFlags(t *testing.T) {
	bin := os.Getenv("HEIMDALL_TEST_OMP")
	if bin == "" {
		t.Skip("set HEIMDALL_TEST_OMP for installed-binary validation")
	}
	home := t.TempDir()
	agent := filepath.Join(home, "agent")
	os.MkdirAll(agent, 0700)
	cfg, _ := json.Marshal(ompEmployeeSettings(home))
	os.WriteFile(filepath.Join(agent, "config.yml"), cfg, 0600)
	policy, err := employeeArgs("omp", Launch{Home: home}, nil, agent)
	if err != nil {
		t.Fatal(err)
	}
	args := append(slices.Clone(defs["omp"].args), "--session-dir", filepath.Join(home, "s"), "--continue", "--model", "openai/gpt-4o")
	args = append(args, policy...)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "PI_CODING_AGENT_DIR=" + agent, "PATH=/usr/bin:/bin", "OPENAI_API_KEY=dummy", "MEMENTO_PROCESSING=1"}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, _ := cmd.StdoutPipe()
	in, _ := cmd.StdinPipe()
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); cmd.Process.Kill(); cmd.Wait() }()
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		if strings.Contains(sc.Text(), `"type":"ready"`) {
			t.Logf("OMP RPC ready with %s", strings.Join(policy, " "))
			return
		}
	}
	cmd.Wait()
	t.Fatalf("OMP did not start the employee launch: %s", stderr.String())
}

// MEL-846: Codex registers apply_patch (and multi-agent v2's sub-agent tools)
// from model catalog fields alone; the lease pins the release's bundled
// catalog with those fields removed, keeping
// every other field (as the release printed it, as the employee).
func TestCodexLeaseCatalogDropsApplyPatch(t *testing.T) {
	l, dir := leaseLaunch(t)
	fake := filepath.Join(t.TempDir(), "codex")
	write := func(body string) {
		os.WriteFile(fake, []byte("#!/bin/sh\n[ \"$*\" = \"debug models --bundled\" ] || exit 9\n[ \"$CODEX_HOME\" = \""+dir+"\" ] || exit 8\ncat <<'JSON'\n"+body+"\nJSON\n"), 0755)
	}
	write(`{"models":[{"slug":"m-1","apply_patch_tool_type":"freeform","multi_agent_version":"v2","shell_type":"unified_exec","future_field":{"x":1}},{"slug":"m-2","apply_patch_tool_type":"function"}],"etag":"e"}`)
	l.Path = fake
	args, err := codexLeaseCatalog(context.Background(), dir, l, []string{"CODEX_HOME=" + dir, "PATH=/usr/bin:/bin"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "model-catalog.json")
	if strings.Join(args, " ") != "-c model_catalog_json="+strconvQuote(path) {
		t.Fatal(args)
	}
	var got struct {
		Models []map[string]any `json:"models"`
		Etag   string           `json:"etag"`
	}
	if err := json.Unmarshal([]byte(readJSONFile(t, path)), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Models) != 2 || got.Etag != "e" || got.Models[0]["shell_type"] != "unified_exec" || got.Models[0]["future_field"] == nil {
		t.Fatalf("catalog fields lost: %+v", got)
	}
	for _, m := range got.Models {
		if v, ok := m["apply_patch_tool_type"]; !ok || v != nil {
			t.Fatalf("apply_patch still offered: %v", m)
		}
		if v, ok := m["multi_agent_version"]; !ok || v != nil {
			t.Fatalf("sub-agent tools still offered: %v", m)
		}
	}
	for _, bad := range []string{`{"models":[]}`, `not json`, `{"models":["m"]}`} {
		write(bad)
		if _, err := codexLeaseCatalog(context.Background(), t.TempDir(), l, []string{"CODEX_HOME=" + dir}); err == nil {
			t.Fatalf("catalog %q accepted", bad)
		}
	}
}
