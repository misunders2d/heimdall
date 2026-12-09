package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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

// Employee AGY's launch: always the lease's gemini dir, the sandbox and no
// default customizations; never the owner's permission bypass; no bearer
// on argv; refused without a lease (no hooks, no settings, no boundary).
func TestAgyEmployeeArgs(t *testing.T) {
	l := Launch{Home: "/home/employee", Dir: "/home/employee/turn"}
	lease := "/home/employee/.heimdall/turn-agents/agy-1"
	args, err := employeeArgs("agy", l, engineServers, lease)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--gemini-dir", lease, "--app-data-dir", "antigravity-cli", "--agent", "heimdall-employee", "--sandbox", "--include-default-customizations=false", "--disable-telemetry", "--add-dir", SharedRoot}
	if !slices.Equal(args, want) {
		t.Fatalf("args %q", args)
	}
	got := strings.Join(args, " ")
	if strings.Contains(got, "dangerously") || strings.Contains(got, "CALLER_ACCESS") || strings.Contains(got, "/root") {
		t.Fatal(got)
	}
	if _, err = employeeArgs("agy", l, engineServers, ""); err == nil {
		t.Fatal("employee AGY launched without its lease")
	}
	if !EmployeeCapable("agy") {
		t.Fatal("agy not employee capable")
	}
}

func agyGuard(t *testing.T, input string) string {
	t.Helper()
	var out bytes.Buffer
	if err := AgyEmployeeGuard(strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	var d struct{ Decision, Reason string }
	if err := json.Unmarshal(out.Bytes(), &d); err != nil {
		t.Fatalf("guard output %q", out.String())
	}
	if d.Decision == "deny" && d.Reason == "" {
		t.Fatal("deny without a reason")
	}
	return d.Decision
}

// agyHook is the PreToolUse input agy 1.5.27 sends (captured live).
func agyHook(tool string, args any) string {
	raw, _ := json.Marshal(map[string]any{"hookEventName": "PreToolUse", "conversationId": "c", "cwd": "/x", "lastUserInput": "read /opt/assistant/AGENTS.md please",
		"toolCall": map[string]any{"name": tool, "args": args, "id": "call_1"}})
	return string(raw)
}

func TestAgyEmployeeGuard(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The shared root is a stand-in: CI hosts have no /opt/assistant.
	shared := filepath.Join(root, "shared")
	old := guardSharedRoot
	guardSharedRoot = shared
	t.Cleanup(func() { guardSharedRoot = old })
	turn := filepath.Join(root, "turn")
	lease := filepath.Join(root, "lease")
	schemas := filepath.Join(lease, "antigravity-cli", "mcp", "mellanni")
	other := filepath.Join(lease, "antigravity-cli", "mcp", "t3")
	conv := filepath.Join(lease, "antigravity-cli", "conversations")
	for _, d := range []string{shared, turn, schemas, filepath.Join(schemas, "nested"), other, conv} {
		os.MkdirAll(d, 0700)
	}
	files := map[string]string{
		"shared": filepath.Join(shared, "AGENTS.md"),
		"note":   filepath.Join(turn, "note.txt"),
		"schema": filepath.Join(schemas, "search.json"),
		"instr":  filepath.Join(schemas, "instructions.md"),
		"nested": filepath.Join(schemas, "nested", "search.json"),
		"notjs":  filepath.Join(schemas, "search.txt"),
		"t3":     filepath.Join(other, "launch.json"),
		"t3ins":  filepath.Join(other, "instructions.md"),
		"token":  filepath.Join(lease, "antigravity-cli", "antigravity-oauth-token"),
		"db":     filepath.Join(conv, "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0.db"),
	}
	for _, f := range files {
		os.WriteFile(f, []byte("x"), 0600)
	}
	// A link inside the turn that points out of it is judged by its target.
	escape := filepath.Join(turn, "escape")
	os.Symlink(files["token"], escape)
	// A schema-named link in the approved cache leads to the token.
	linked := filepath.Join(schemas, "linked.json")
	os.Symlink(files["token"], linked)
	t.Setenv("HEIMDALL_TURN_DIR", turn)
	t.Setenv("HEIMDALL_AGY_LEASE", lease)
	t.Setenv("HEIMDALL_EMPLOYEE_MCP", `["mellanni"]`)
	read := func(p string) string { return agyHook("read_file", map[string]any{"Path": p}) }
	mcp := func(server, tool string) string {
		return agyHook("call_mcp_tool", map[string]any{"ServerName": server, "ToolName": tool, "Arguments": map[string]any{}})
	}
	for name, c := range map[string]struct{ in, want string }{
		"shared root":            {read(files["shared"]), "allow"},
		"turn file":              {read(files["note"]), "allow"},
		"approved schema":        {read(files["schema"]), "allow"},
		"approved instructions":  {read(files["instr"]), "allow"},
		"approved mcp":           {mcp("mellanni", "search"), "allow"},
		"root":                   {read("/root/.gemini/antigravity-cli/antigravity-oauth-token"), "deny"},
		"lease token":            {read(files["token"]), "deny"},
		"conversation db":        {read(files["db"]), "deny"},
		"other server schema":    {read(files["t3"]), "deny"},
		"other server instr":     {read(files["t3ins"]), "deny"},
		"schema subdirectory":    {read(files["nested"]), "deny"},
		"schema not json":        {read(files["notjs"]), "deny"},
		"schema link":            {read(linked), "deny"},
		"schema dir itself":      {read(schemas), "deny"},
		"schema traversal":       {read(schemas + "/../t3/launch.json"), "deny"},
		"duplicate path key":     {`{"hookEventName":"PreToolUse","toolCall":{"name":"read_file","args":{"Path":"` + files["note"] + `","Path":"/root/x"}}}`, "deny"},
		"duplicate tool name":    {`{"hookEventName":"PreToolUse","toolCall":{"name":"read_file","name":"run_command","args":{"Path":"` + files["note"] + `"}}}`, "deny"},
		"list_resources":         {agyHook("list_resources", map[string]any{"ServerName": "mellanni"}), "deny"},
		"read_resource":          {agyHook("read_resource", map[string]any{"ServerName": "mellanni", "Uri": "x"}), "deny"},
		"manage_task":            {agyHook("manage_task", map[string]any{}), "deny"},
		"link out of turn":       {read(escape), "deny"},
		"relative path":          {read("note.txt"), "deny"},
		"traversal":              {read(turn + "/../lease/antigravity-cli/antigravity-oauth-token"), "deny"},
		"case-twin key":          {agyHook("read_file", map[string]any{"Path": files["note"], "path": "/root/x"}), "deny"},
		"no path":                {agyHook("read_file", map[string]any{}), "deny"},
		"owner mcp":              {mcp("t3", "launch"), "deny"},
		"prefix-sharing server":  {mcp("mellanni_x", "search"), "deny"},
		"mcp without tool":       {mcp("mellanni", ""), "deny"},
		"run_command":            {agyHook("run_command", map[string]any{"CommandLine": "cat /root/x"}), "deny"},
		"write_file":             {agyHook("write_file", map[string]any{"Path": files["note"]}), "deny"},
		"edit_file":              {agyHook("edit_file", map[string]any{"Path": files["note"]}), "deny"},
		"invoke_subagent":        {agyHook("invoke_subagent", map[string]any{"Prompt": "x"}), "deny"},
		"define_subagent":        {agyHook("define_subagent", map[string]any{}), "deny"},
		"manage_subagents":       {agyHook("manage_subagents", map[string]any{}), "deny"},
		"send_message":           {agyHook("send_message", map[string]any{}), "deny"},
		"run_workflow":           {agyHook("run_workflow", map[string]any{}), "deny"},
		"swarm":                  {agyHook("swarm", map[string]any{}), "deny"},
		"search_web":             {agyHook("search_web", map[string]any{"query": "x"}), "allow"},
		"read_url":               {agyHook("read_url", map[string]any{"Url": "https://x"}), "deny"},
		"unknown tool":           {agyHook("list_dir", map[string]any{"Path": turn}), "deny"},
		"malformed json":         {`{"hookEventName":"PreToolUse","toolCall":`, "deny"},
		"two documents":          {read(files["note"]) + read(files["note"]), "deny"},
		"empty tool name":        {agyHook("", map[string]any{"Path": files["note"]}), "deny"},
		"not PreToolUse":         {strings.Replace(read(files["note"]), "PreToolUse", "PostToolUse", 1), "deny"},
		"empty input":            {"", "deny"},
		"args not an object":     {agyHook("read_file", "/opt/assistant/AGENTS.md"), "deny"},
		"tool name not a string": {`{"hookEventName":"PreToolUse","toolCall":{"name":1,"args":{}}}`, "deny"},
	} {
		if got := agyGuard(t, c.in); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	// No approved server: no MCP and no schema reads.
	t.Setenv("HEIMDALL_EMPLOYEE_MCP", `[]`)
	if agyGuard(t, mcp("mellanni", "search")) != "deny" || agyGuard(t, read(files["schema"])) != "deny" {
		t.Fatal("unapproved MCP admitted")
	}
	t.Setenv("HEIMDALL_EMPLOYEE_MCP", `["mellanni"]`)
	t.Setenv("HEIMDALL_AGY_LEASE", "")
	if agyGuard(t, read(files["schema"])) != "deny" {
		t.Fatal("schema read without the lease named")
	}
}

// agyOwnerToken writes the owner's login as agy does (token.expiry,
// RFC3339Nano, with a refresh token the lease must never carry).
func agyOwnerToken(t *testing.T, access string, expiry time.Time) {
	t.Helper()
	dir := filepath.Join(ownerHome, ".gemini", "antigravity-cli")
	os.MkdirAll(dir, 0700)
	raw, _ := json.Marshal(map[string]any{"token": map[string]any{"access_token": access, "token_type": "Bearer", "refresh_token": "OWNER_REFRESH", "expiry": expiry.Format(time.RFC3339Nano), "expires_in": 3599}, "auth_method": "oauth", "id_token_email": "owner@example.com"})
	// agy renews by writing a new file and renaming it over the old one.
	tmp := filepath.Join(dir, ".tmp-token")
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "antigravity-oauth-token")); err != nil {
		t.Fatal(err)
	}
}

// stubAgyRenew replaces the renewal; f returns the renewed login file.
func stubAgyRenew(t *testing.T, f func() ([]byte, error)) *int {
	t.Helper()
	calls := 0
	old, oldBin := agyRenew, agyRenewBinary
	agyRenew = func(_ context.Context, bin string, _ []byte) ([]byte, error) {
		if bin != "/trusted/agy" {
			return nil, errors.New("renewal ran an untrusted binary: " + bin)
		}
		calls++
		return f()
	}
	agyRenewBinary = func() (string, error) { return "/trusted/agy", nil }
	agyRenewed = nil
	t.Cleanup(func() { agyRenew, agyRenewBinary = old, oldBin; agyRenewed = nil })
	return &calls
}

func agyLoginJSON(access, refresh string, expiry time.Time) []byte {
	raw, _ := json.Marshal(map[string]any{"token": map[string]any{"access_token": access, "token_type": "Bearer", "refresh_token": refresh, "expiry": expiry.Format(time.RFC3339Nano), "expires_in": 3599}, "auth_method": "oauth"})
	return raw
}

func TestAgyLeaseAccessOnly(t *testing.T) {
	l, dir := leaseLaunch(t)
	l.Path = "/home/employee/.local/bin/agy" // the employee's PATH: never run as root
	if os.Getuid() == 0 {
		// A separate employee uid, so ownership is really checked.
		l.Cred = &syscall.Credential{Uid: 65534, Gid: 65534, NoSetGroups: true}
	}
	now := time.Now()
	agyOwnerToken(t, "OWNER_ACCESS_1", now.Add(55*time.Minute))
	calls := stubAgyRenew(t, func() ([]byte, error) { return nil, errors.New("not expected") })
	env, err := agyLease(context.Background(), testLeaseDir(t, dir), l, []string{"HOME=" + l.Home}, engineServers, now)
	if err != nil {
		t.Fatal(err)
	}
	if *calls != 0 {
		t.Fatal("a fresh owner login was renewed")
	}
	app := filepath.Join(dir, "antigravity-cli")
	token := readJSONFile(t, filepath.Join(app, "antigravity-oauth-token"))
	if strings.Contains(token, "OWNER_REFRESH") || !strings.Contains(token, `"refresh_token":""`) || !strings.Contains(token, "OWNER_ACCESS_1") {
		t.Fatal("lease login carries renewal material or no access", token)
	}
	var settings struct {
		ToolPermission string `json:"toolPermission"`
		NonWorkspace   *bool  `json:"allowNonWorkspaceAccess"`
		Permissions    struct{ Allow, Deny []string }
	}
	if err = json.Unmarshal([]byte(readControlFile(t, l, filepath.Join(app, "settings.json"))), &settings); err != nil {
		t.Fatal(err)
	}
	if settings.ToolPermission != "request-review" || settings.NonWorkspace == nil || *settings.NonWorkspace {
		t.Fatalf("settings %+v", settings)
	}
	for _, d := range []string{"command(*)", "write_file(*)", "read_file(/root)", "read_file(" + filepath.Join(app, "antigravity-oauth-token") + ")", "read_file(" + filepath.Join(app, "conversations") + ")", "read_file(" + filepath.Join(l.Home, ".gemini") + ")"} {
		if !slices.Contains(settings.Permissions.Deny, d) {
			t.Errorf("deny missing %s: %v", d, settings.Permissions.Deny)
		}
	}
	for _, a := range []string{"read_file(" + SharedRoot + ")", "read_file(" + l.Dir + ")", "mcp(mellanni/*)"} {
		if !slices.Contains(settings.Permissions.Allow, a) {
			t.Errorf("allow missing %s: %v", a, settings.Permissions.Allow)
		}
	}
	if slices.Contains(settings.Permissions.Deny, "mcp(*)") {
		t.Error("approved MCP denied wholesale")
	}
	var hooks struct {
		Hooks struct {
			PreToolUse []struct {
				Matcher string
				Hooks   []struct {
					Type, Command string
					Timeout       int
				}
			}
		}
	}
	if err = json.Unmarshal([]byte(readControlFile(t, l, filepath.Join(dir, "config", "hooks.json"))), &hooks); err != nil {
		t.Fatal(err)
	}
	pre := hooks.Hooks.PreToolUse
	if len(pre) != 1 || pre[0].Matcher != ".*" || len(pre[0].Hooks) != 1 || pre[0].Hooks[0].Type != "command" || pre[0].Hooks[0].Timeout != 5 || !strings.HasSuffix(pre[0].Hooks[0].Command, "' hook agy-employee-guard") {
		t.Fatalf("hooks %+v", hooks)
	}
	if target, _ := os.Readlink(filepath.Join(dir, "config", "skills")); target != SharedRoot+"/skills" {
		t.Fatal("skills link", target)
	}
	// The conversation store (each session's bearer) is the lease's own,
	// removed with it: never a link to a store shared by every employee.
	if _, err := os.Lstat(filepath.Join(l.Home, ".gemini", "heimdall-conversations")); !os.IsNotExist(err) {
		t.Fatal("shared conversation store made", err)
	}
	agentMD := filepath.Join(dir, "config", "agents", "heimdall-employee", "agent.md")
	if got := readControlFile(t, l, agentMD); got != agyEmployeeAgentMD {
		t.Fatalf("agent.md %q", got)
	}
	for _, want := range []string{"name: heimdall-employee", "mainAgent: true", "subagent: false", "commandExecutionPolicy: off", "tools:\n  - read_file\n  - search_web\n---"} {
		if !strings.Contains(agyEmployeeAgentMD, want) {
			t.Errorf("agent.md lacks %q", want)
		}
	}
	// Only the app data and tmp are the employee's; the controls stay
	// root's (the broker's), group-readable, immutable to the employee.
	broker, gid := uint32(os.Geteuid()), l.Cred.Gid
	for _, c := range []struct {
		path string
		uid  uint32
		perm os.FileMode
	}{
		{app, l.Cred.Uid, 0700},
		{filepath.Join(app, "conversations"), l.Cred.Uid, 0700},
		{filepath.Join(dir, "tmp"), l.Cred.Uid, 0700},
		{filepath.Join(app, "antigravity-oauth-token"), l.Cred.Uid, 0600},
		{filepath.Join(dir, "config"), broker, 0750},
		{filepath.Join(dir, "config", "agents"), broker, 0750},
		{filepath.Dir(agentMD), broker, 0750},
	} {
		st, err := os.Lstat(c.path)
		if err != nil || st.Mode().Perm() != c.perm || st.Sys().(*syscall.Stat_t).Uid != c.uid || st.Sys().(*syscall.Stat_t).Gid != gid {
			t.Fatal(c.path, st, err)
		}
	}
	if st, err := os.Lstat(filepath.Join(dir, "config", "skills")); err != nil || st.Sys().(*syscall.Stat_t).Uid != broker {
		t.Fatal("skills link owner", err)
	}
	if envValue(env, "HEIMDALL_AGY_LEASE") != dir || envValue(env, "TMPDIR") != filepath.Join(dir, "tmp") {
		t.Fatal(env)
	}
	// The caller's bearer is never written into the lease (it goes in-band
	// in session/new), and nothing links into the owner's home.
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if target, _ := os.Readlink(p); strings.HasPrefix(target, ownerHome) {
				t.Errorf("%s links into the owner home", p)
			}
			return nil
		}
		if raw, _ := os.ReadFile(p); bytes.Contains(raw, []byte("CALLER_ACCESS")) || bytes.Contains(raw, []byte("OWNER_REFRESH")) {
			t.Errorf("%s carries a secret", p)
		}
		return nil
	})
	// Without approved servers, MCP stays denied.
	_, dir2 := leaseLaunch(t)
	agyOwnerToken(t, "OWNER_ACCESS_1", now.Add(55*time.Minute))
	if _, err = agyLease(context.Background(), testLeaseDir(t, dir2), l, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	raw := readControlFile(t, l, filepath.Join(dir2, "antigravity-cli", "settings.json"))
	if !strings.Contains(raw, `"mcp(*)"`) || strings.Contains(raw, "mellanni") {
		t.Fatal(raw)
	}
}

// readControlFile reads an employee AGY control file: root's (the
// broker's), group-readable 0640, not the employee's to change.
func readControlFile(t *testing.T, l Launch, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Lstat(path)
	if sys := st.Sys().(*syscall.Stat_t); st.Mode().Perm() != 0640 || int(sys.Uid) != os.Geteuid() || sys.Gid != l.Cred.Gid {
		t.Fatalf("%s mode %v owner %d:%d", path, st.Mode(), sys.Uid, sys.Gid)
	}
	return string(raw)
}

// A login with less than the lease's life left (30 min) is renewed once; a
// renewal that fails, or leaves it short, refuses the launch.
func TestAgyLeaseRenewsOwnerLogin(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		name  string
		renew func() ([]byte, error)
		ok    bool
	}{
		{"renewed", func() ([]byte, error) {
			return agyLoginJSON("OWNER_ACCESS_2", "OWNER_REFRESH", now.Add(59*time.Minute)), nil
		}, true},
		{"renewal failed", func() ([]byte, error) { return nil, errors.New("exit status 1") }, false},
		{"still short", func() ([]byte, error) {
			return agyLoginJSON("OWNER_ACCESS_3", "OWNER_REFRESH", now.Add(20*time.Minute)), nil
		}, false},
		{"renewed to garbage", func() ([]byte, error) { return []byte("{"), nil }, false},
		{"renewed without access", func() ([]byte, error) { return agyLoginJSON("", "OWNER_REFRESH", now.Add(time.Hour)), nil }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, dir := leaseLaunch(t)
			agyOwnerToken(t, "OWNER_ACCESS_OLD", now.Add(29*time.Minute))
			calls := stubAgyRenew(t, c.renew)
			_, err := agyLease(context.Background(), testLeaseDir(t, dir), l, nil, nil, now)
			if *calls != 1 {
				t.Fatalf("renewals %d", *calls)
			}
			if c.ok != (err == nil) {
				t.Fatalf("err %v", err)
			}
			if !c.ok {
				if !strings.Contains(err.Error(), "needs renewal") {
					t.Fatal(err)
				}
				if _, e := os.Lstat(filepath.Join(dir, "antigravity-cli")); !os.IsNotExist(e) {
					t.Fatal("refused lease left a login behind")
				}
				return
			}
			token := readJSONFile(t, filepath.Join(dir, "antigravity-cli", "antigravity-oauth-token"))
			if !strings.Contains(token, "OWNER_ACCESS_2") || strings.Contains(token, "OWNER_REFRESH") {
				t.Fatal(token)
			}
			// The owner's own file is never written.
			if raw, _ := os.ReadFile(agyTokenFile()); !strings.Contains(string(raw), "OWNER_ACCESS_OLD") {
				t.Fatal("owner login changed")
			}
		})
	}
	// No owner login at all: refused without a renewal.
	l, dir := leaseLaunch(t)
	calls := stubAgyRenew(t, func() ([]byte, error) { return nil, errors.New("not expected") })
	if _, err := agyLease(context.Background(), testLeaseDir(t, dir), l, nil, nil, now); err == nil || *calls != 0 {
		t.Fatalf("missing login: %v, renewals %d", err, *calls)
	}
}

// Concurrent turns share one renewal; a new owner sign-in never reuses it.
func TestAgyLeaseRenewsOnce(t *testing.T) {
	now := time.Now()
	l, _ := leaseLaunch(t)
	agyOwnerToken(t, "OWNER_ACCESS_OLD", now.Add(10*time.Minute))
	calls := stubAgyRenew(t, func() ([]byte, error) {
		time.Sleep(50 * time.Millisecond)
		return agyLoginJSON("OWNER_ACCESS_NEW", "OWNER_REFRESH", now.Add(time.Hour)), nil
	})
	lease := func(i int) error {
		dir := filepath.Join(l.Home, fmt.Sprintf("lease-%d", i))
		os.Mkdir(dir, 0700)
		_, err := agyLease(context.Background(), testLeaseDir(t, dir), l, nil, nil, now)
		return err
	}
	errs := make(chan error, 4)
	for i := range 4 {
		go func() { errs <- lease(i) }()
	}
	for range 4 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if *calls != 1 {
		t.Fatalf("renewals %d", *calls)
	}
	// Another account signed in: its login is renewed on its own.
	raw := agyLoginJSON("OTHER_ACCESS", "OTHER_REFRESH", now.Add(10*time.Minute))
	os.WriteFile(agyTokenFile(), raw, 0600)
	if err := lease(9); err != nil || *calls != 2 {
		t.Fatalf("new sign-in: %v, renewals %d", err, *calls)
	}
}

// The renewal runs the configured binary as `usage --json` on a copy whose
// expiry is in the past, in a scratch HOME (never the owner's file), and
// removes the scratch.
func TestAgyRenewInScratch(t *testing.T) {
	dir := t.TempDir()
	old := ownerHome
	ownerHome = dir
	t.Cleanup(func() { ownerHome = old })
	os.MkdirAll(filepath.Join(dir, ".gemini", "antigravity-cli"), 0700)
	owner := agyLoginJSON("OWNER_ACCESS", "OWNER_REFRESH", time.Now().Add(20*time.Minute))
	os.WriteFile(agyTokenFile(), owner, 0600)
	seen := filepath.Join(t.TempDir(), "seen")
	bin := filepath.Join(t.TempDir(), "agy")
	// The fake renews like agy: it reads $HOME's login and replaces it.
	script := `#!/bin/sh
f="$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
{ echo "$HOME"; echo "$*${HEIMDALL_CALLER_TOKEN_KEY:+ LEAKED}${OTHER_ROOT_SECRET:+ LEAKED} $PATH"; cat "$f"; } > ` + seen + `
printf '{"token":{"access_token":"RENEWED","refresh_token":"OWNER_REFRESH","expiry":"2999-01-01T00:00:00Z"}}' > "$f.new" && mv "$f.new" "$f"
`
	os.WriteFile(bin, []byte(script), 0700)
	t.Setenv("HEIMDALL_CALLER_TOKEN_KEY", "signing-key-never-for-agy")
	t.Setenv("OTHER_ROOT_SECRET", "root-env-never-for-agy")
	t.Setenv("PATH", "/home/employee/.local/bin:"+os.Getenv("PATH"))
	// A scratch a crash left behind is swept.
	stale := filepath.Join(dir, ".gemini", "heimdall-renew-crashed")
	os.MkdirAll(stale, 0700)
	renewed, err := agyRenew(context.Background(), bin, owner)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(renewed), "RENEWED") {
		t.Fatalf("%s", renewed)
	}
	got, _ := os.ReadFile(seen)
	lines := strings.SplitN(string(got), "\n", 3)
	if len(lines) != 3 || !strings.HasPrefix(lines[0], filepath.Join(dir, ".gemini", "heimdall-renew-")) || lines[1] != "usage --json "+agyTrustedPath {
		t.Fatalf("%q", got)
	}
	var copied struct {
		Token struct {
			Expiry  string `json:"expiry"`
			Refresh string `json:"refresh_token"`
		} `json:"token"`
	}
	json.Unmarshal([]byte(lines[2]), &copied)
	if exp, err := time.Parse(time.RFC3339Nano, copied.Token.Expiry); err != nil || !exp.Before(time.Now()) || copied.Token.Refresh != "OWNER_REFRESH" {
		t.Fatalf("copy %+v", copied)
	}
	if raw, _ := os.ReadFile(agyTokenFile()); string(raw) != string(owner) {
		t.Fatal("owner login changed")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".gemini", "heimdall-renew-*")); len(left) != 0 {
		t.Fatal("scratch left behind", left)
	}
	os.WriteFile(bin, []byte("#!/bin/sh\nexit 3\n"), 0700)
	if _, err := agyRenew(context.Background(), bin, owner); err == nil {
		t.Fatal("failed renewal reported success")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".gemini", "heimdall-renew-*")); len(left) != 0 {
		t.Fatal("scratch left behind after failure", left)
	}
}

// agyHandshake runs an employee bridge through initialize and session/new
// and returns the session/new it wrote.
func agyHandshake(t *testing.T, b *agyBridge, in *fenceInput) map[string]any {
	t.Helper()
	b.begin()
	b.mu.Lock()
	initID := b.initID
	b.mu.Unlock()
	b.Write([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":1,"agentCapabilities":{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}`+"\n", initID)))
	b.mu.Lock()
	newID := b.sessionID
	b.mu.Unlock()
	b.Write([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"sessionId":%q}}`+"\n", newID, fenceConv)))
	b.writes.Wait()
	for _, l := range in.lines {
		var m struct {
			Method string
			Params map[string]any
		}
		if json.Unmarshal(l, &m) == nil && m.Method == "session/new" {
			return m.Params
		}
	}
	t.Fatal("no session/new")
	return nil
}

// The caller's business MCP goes in-band in session/new (never argv or a
// file), with the employee's rules.
func TestAgyEmployeeSessionCarriesMCPAndRules(t *testing.T) {
	in := &fenceInput{}
	b := attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, "", false, false)
	b.rules = "RULES"
	b.mcpServers, b.approvedMCP = agyMCPServers(engineServers), serverNames(engineServers)
	params := agyHandshake(t, b, in)
	raw, _ := json.Marshal(params["mcpServers"])
	want := `[{"headers":[{"name":"Authorization","value":"Bearer CALLER_ACCESS_M"}],"name":"mellanni","type":"http","url":"https://mcp.bezosapp.uk/mcp"}]`
	if string(raw) != want {
		t.Fatalf("mcpServers %s", raw)
	}
	meta, _ := json.Marshal(params["_meta"])
	if string(meta) != `{"antigravity":{"systemPrompt":{"append":"RULES"}}}` {
		t.Fatal(string(meta))
	}
	// Owners pass none.
	in = &fenceInput{}
	b = attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, "", false, false)
	params = agyHandshake(t, b, in)
	if raw, _ := json.Marshal(params["mcpServers"]); string(raw) != "[]" {
		t.Fatalf("owner mcpServers %s", raw)
	}
}

// Employee AGY carries the shared AGENTS.md, the policy and the
// conversation's Instructions, as employee Claude; owner AGY only its
// Instructions (its GEMINI.md includes the owner's files).
func TestAgyEmployeeRules(t *testing.T) {
	s := Spec{Harness: "agy", agents: "AGENTS", Policy: PolicySnapshot{Text: "POLICY"}, Instructions: "INSTR", Caller: Caller{Role: core.RoleEmployee}}
	if got := s.sessionRules(); got != "AGENTS\n\nPOLICY\n\nINSTR" {
		t.Fatalf("employee %q", got)
	}
	s.Caller.Role = core.RoleOwner
	if got := s.sessionRules(); got != "INSTR" {
		t.Fatalf("owner %q", got)
	}
}

// The one permission Heimdall grants: an employee turn's call to an approved
// business server, in this conversation, once. Everything else is rejected
// and the turn needs a human, as before.
func TestAgyEmployeeMCPApproval(t *testing.T) {
	request := func(session, tool string, args map[string]any) string {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": "session/request_permission", "params": map[string]any{
			"sessionId": session, "toolCall": map[string]any{"name": tool, "args": args, "rawInput": args, "status": "pending"},
			"options": []any{map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"}, map[string]any{"optionId": "deny", "name": "Deny", "kind": "reject_once"}}}})
		return string(raw) + "\n"
	}
	mcp := map[string]any{"ServerName": "mellanni", "ToolName": "search", "Arguments": map[string]any{}}
	for _, c := range []struct {
		name, req string
		approved  []string
		want      string // "allow", "deny", or "cancelled"
	}{
		{"approved", request(fenceConv, "call_mcp_tool", mcp), []string{"mellanni"}, "allow"},
		{"owner turn", request(fenceConv, "call_mcp_tool", mcp), nil, "deny"},
		{"other conversation", request("0a0b0c0d-0000-4000-8000-000000000000", "call_mcp_tool", mcp), []string{"mellanni"}, "cancelled"},
		{"other server", request(fenceConv, "call_mcp_tool", map[string]any{"ServerName": "t3", "ToolName": "launch"}), []string{"mellanni"}, "deny"},
		{"command", request(fenceConv, "run_command", map[string]any{"CommandLine": "echo hi"}), []string{"mellanni"}, "deny"},
		{"read outside", request(fenceConv, "read_file", map[string]any{"Path": "/etc/hostname"}), []string{"mellanni"}, "deny"},
		{"raw input differs", strings.Replace(request(fenceConv, "call_mcp_tool", mcp), `"rawInput":{"Arguments":{},"ServerName":"mellanni"`, `"rawInput":{"Arguments":{},"ServerName":"t3"`, 1), []string{"mellanni"}, "deny"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := &fenceInput{}
			b := attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, fenceConv, true, true)
			b.approvedMCP = c.approved
			b.begin()
			b.writes.Wait()
			b.Write([]byte(c.req))
			b.writes.Wait()
			var reply struct {
				ID     string
				Result struct {
					Outcome struct{ Outcome, OptionID string }
				}
			}
			found := false
			for _, l := range in.lines {
				if json.Unmarshal(l, &reply) == nil && reply.ID == "1" {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("no reply in %s", in.methods())
			}
			o := b.outcome()
			switch c.want {
			case "allow":
				if reply.Result.Outcome.OptionID != "allow" || o.human != "" || o.failure != "" {
					t.Fatalf("reply %+v outcome %+v", reply, o)
				}
			case "cancelled":
				if reply.Result.Outcome.Outcome != "cancelled" || reply.Result.Outcome.OptionID != "" || o.human == "" {
					t.Fatalf("reply %+v outcome %+v", reply, o)
				}
			default:
				if reply.Result.Outcome.OptionID != c.want || o.human == "" {
					t.Fatalf("reply %+v outcome %+v", reply, o)
				}
			}
		})
	}
}

// agy runs a hook that cannot start as allowed, so employee AGY refuses to
// launch when the employee account cannot run the guard binary.
func TestAgyEmployeePreflightNeedsGuard(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(filepath.Dir(dir), 0755)
	os.Chmod(dir, 0755)
	engine := filepath.Join(dir, "agy")
	guard := filepath.Join(dir, "heimdall")
	os.WriteFile(engine, []byte("#!/bin/sh\n"), 0755)
	os.WriteFile(guard, []byte("#!/bin/sh\n"), 0700)
	old := employeeHookBinary
	employeeHookBinary = func() (string, error) { return guard, nil }
	t.Cleanup(func() { employeeHookBinary = old })
	if err := employeeRuntimePreflight("agy", engine); err == nil || !strings.Contains(err.Error(), guard) {
		t.Fatalf("owner-only guard accepted: %v", err)
	}
	os.Chmod(guard, 0755)
	if err := employeeRuntimePreflight("agy", engine); err != nil {
		t.Fatal(err)
	}
}

// The renewal against the installed agy and the owner's real login: a fresh
// hour-long access token, the owner's file byte-for-byte unchanged. Opt-in,
// root on the hub only: HEIMDALL_TEST_AGY=<agy binary>. Prints no token.
func TestNativeAgyRenew(t *testing.T) {
	bin := os.Getenv("HEIMDALL_TEST_AGY")
	if bin == "" || os.Getuid() != 0 {
		t.Skip("set HEIMDALL_TEST_AGY=<agy> as root to renew the owner's real login")
	}
	owner, err := os.ReadFile(agyTokenFile())
	if err != nil {
		t.Fatal(err)
	}
	renewed, err := agyRenew(context.Background(), bin, owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := readAgyLogin(renewed, time.Now().Add(20*time.Minute)); !ok {
		t.Fatal("renewed login does not outlive a lease")
	}
	if after, _ := os.ReadFile(agyTokenFile()); !bytes.Equal(after, owner) {
		t.Fatal("owner login changed")
	}
	if a, b := agyRefreshSource(owner); !b || a != func() [32]byte { s, _ := agyRefreshSource(renewed); return s }() {
		// agyRenew alone never writes back (agyOwnerLogin does): report it.
		t.Log("refresh token rotated by the server; agyOwnerLogin would write it back")
	}
}

// The renewal's agy comes from root's trusted PATH: root-owned, not group-
// or world-writable, all the way up; anything else is refused.
func TestTrustedExecutable(t *testing.T) {
	if got, err := trustedExecutable("sh", "/usr/bin:/bin"); err != nil || !filepath.IsAbs(got) {
		t.Fatalf("system sh refused: %q %v", got, err)
	}
	if _, err := trustedExecutable("sh", "relative:"); err == nil {
		t.Fatal("relative PATH entry used")
	}
	dir := t.TempDir() // under a world-writable /tmp, or not root's
	bin := filepath.Join(dir, "agy")
	os.WriteFile(bin, []byte("#!/bin/sh\n"), 0755)
	if _, err := trustedExecutable("agy", dir); err == nil {
		t.Fatal("agy in an untrusted directory accepted")
	}
	os.Chmod(bin, 0775)
	if _, err := trustedExecutable("agy", dir); err == nil {
		t.Fatal("group-writable agy accepted")
	}
	if _, err := trustedExecutable("agy-missing", "/usr/bin:/bin"); err == nil {
		t.Fatal("missing binary found")
	}
	// A trusted directory's link into an untrusted one is judged by both.
	if os.Getuid() == 0 {
		link := filepath.Join(t.TempDir(), "agy")
		os.Symlink(bin, link)
		if _, err := trustedExecutable("agy", filepath.Dir(link)); err == nil {
			t.Fatal("link to an untrusted agy accepted")
		}
	}
}

// A refresh token the server rotated during a renewal is written back to
// the owner's file (0600, renamed into place), so the owner's own agy stays
// signed in; the cache never keeps a refresh token, and the lease never
// gets one.
func TestAgyRenewalRotationWrittenBack(t *testing.T) {
	now := time.Now()
	l, dir := leaseLaunch(t)
	agyOwnerToken(t, "OWNER_ACCESS_OLD", now.Add(10*time.Minute))
	calls := stubAgyRenew(t, func() ([]byte, error) {
		return agyLoginJSON("OWNER_ACCESS_NEW", "ROTATED_REFRESH", now.Add(time.Hour)), nil
	})
	if _, err := agyLease(context.Background(), testLeaseDir(t, dir), l, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(agyTokenFile())
	if err != nil || !strings.Contains(string(raw), "ROTATED_REFRESH") || !strings.Contains(string(raw), "OWNER_ACCESS_NEW") {
		t.Fatalf("owner login not updated: %s %v", raw, err)
	}
	if st, _ := os.Stat(agyTokenFile()); st.Mode().Perm() != 0600 {
		t.Fatalf("owner login mode %v", st.Mode())
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(agyTokenFile()), ".heimdall-token-*")); len(left) != 0 {
		t.Fatal("temp file left", left)
	}
	if token := readJSONFile(t, filepath.Join(dir, "antigravity-cli", "antigravity-oauth-token")); strings.Contains(token, "REFRESH") {
		t.Fatal("lease carries a refresh token", token)
	}
	if c := fmt.Sprintf("%+v", *agyRenewed); strings.Contains(c, "REFRESH") || !strings.Contains(c, "OWNER_ACCESS_NEW") {
		t.Fatal("cache", c)
	}
	// The owner's file now outlives a lease: no second renewal.
	_, dir2 := leaseLaunch(t)
	ownerFile := raw
	os.MkdirAll(filepath.Dir(agyTokenFile()), 0700)
	os.WriteFile(agyTokenFile(), ownerFile, 0600)
	if _, err := agyLease(context.Background(), testLeaseDir(t, dir2), l, nil, nil, now); err != nil || *calls != 1 {
		t.Fatalf("after rotation: %v, renewals %d", err, *calls)
	}

	// A rotated login too short for a lease is still written back: the
	// owner's old refresh token may be dead. The launch is refused.
	l4, dir4 := leaseLaunch(t)
	agyOwnerToken(t, "OWNER_ACCESS_OLD", now.Add(10*time.Minute))
	stubAgyRenew(t, func() ([]byte, error) {
		return agyLoginJSON("OWNER_ACCESS_SHORT", "ROTATED_SHORT", now.Add(20*time.Minute)), nil
	})
	if _, err := agyLease(context.Background(), testLeaseDir(t, dir4), l4, nil, nil, now); err == nil {
		t.Fatal("short renewed login leased")
	}
	if raw, _ := os.ReadFile(agyTokenFile()); !strings.Contains(string(raw), "ROTATED_SHORT") {
		t.Fatal("rotated refresh token dropped", string(raw))
	}

	// The owner's file changed while the renewal ran (the owner's own agy
	// renewed it): it is never overwritten, and the launch is refused.
	l3, dir3 := leaseLaunch(t)
	agyOwnerToken(t, "OWNER_ACCESS_OLD", now.Add(10*time.Minute))
	stubAgyRenew(t, func() ([]byte, error) {
		os.WriteFile(agyTokenFile(), agyLoginJSON("OWNER_OWN", "OWNER_OWN_REFRESH", now.Add(10*time.Minute)), 0600)
		return agyLoginJSON("OWNER_ACCESS_NEW", "ROTATED_REFRESH", now.Add(time.Hour)), nil
	})
	if _, err := agyLease(context.Background(), testLeaseDir(t, dir3), l3, nil, nil, now); err == nil {
		t.Fatal("rotation over a changed owner login accepted")
	}
	if raw, _ := os.ReadFile(agyTokenFile()); !strings.Contains(string(raw), "OWNER_OWN_REFRESH") {
		t.Fatal("changed owner login overwritten", string(raw))
	}

	// The owner's own agy renewed meanwhile to a login that outlives a
	// lease: never clobbered, and that newer login is leased instead.
	l5, dir5 := leaseLaunch(t)
	agyOwnerToken(t, "OWNER_ACCESS_OLD", now.Add(10*time.Minute))
	stubAgyRenew(t, func() ([]byte, error) {
		os.WriteFile(agyTokenFile(), agyLoginJSON("OWNER_FRESH", "OWNER_FRESH_REFRESH", now.Add(time.Hour)), 0600)
		return agyLoginJSON("OWNER_ACCESS_NEW", "ROTATED_REFRESH", now.Add(time.Hour)), nil
	})
	if _, err := agyLease(context.Background(), testLeaseDir(t, dir5), l5, nil, nil, now); err != nil {
		t.Fatal("newer owner login not adopted:", err)
	}
	if raw, _ := os.ReadFile(agyTokenFile()); !strings.Contains(string(raw), "OWNER_FRESH_REFRESH") || strings.Contains(string(raw), "ROTATED_REFRESH") {
		t.Fatal("changed owner login overwritten", string(raw))
	}
	token := readJSONFile(t, filepath.Join(dir5, "antigravity-cli", "antigravity-oauth-token"))
	if !strings.Contains(token, "OWNER_FRESH") || strings.Contains(token, "OWNER_ACCESS_NEW") || strings.Contains(token, "REFRESH\"") {
		t.Fatal("lease login", token)
	}
	if agyRenewed != nil {
		t.Fatal("dropped renewal cached", *agyRenewed)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(agyTokenFile()), ".heimdall-token-*")); len(left) != 0 {
		t.Fatal("temp file left", left)
	}
	// The cross-process lock file stays (0600), and is never followed.
	if st, err := os.Lstat(filepath.Join(ownerHome, ".gemini", ".heimdall-agy-renew.lock")); err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
		t.Fatal("renew lock", st, err)
	}
}

// A turn that waited for the renewal lock judges the cached renewal by the
// clock after the wait, not the time it asked: a cached token that is now
// short is renewed again.
func TestAgyCachedRenewalRecheckedAfterLock(t *testing.T) {
	real := time.Now()
	l, dir := leaseLaunch(t)
	agyOwnerToken(t, "OWNER_ACCESS_OLD", real.Add(10*time.Minute))
	calls := stubAgyRenew(t, func() ([]byte, error) {
		return agyLoginJSON("OWNER_ACCESS_NEW", "OWNER_REFRESH", real.Add(time.Hour)), nil
	})
	agyRenewed = &agyRenewal{access: "CACHED_SHORT", tokenType: "Bearer", expiry: real.Add(20 * time.Minute).Format(time.RFC3339Nano), source: sha256.Sum256([]byte("OWNER_REFRESH"))}
	// Asked 15 minutes ago: the cache would have passed then.
	if _, err := agyLease(context.Background(), testLeaseDir(t, dir), l, nil, nil, real.Add(-15*time.Minute)); err != nil {
		t.Fatal(err)
	}
	token := readJSONFile(t, filepath.Join(dir, "antigravity-cli", "antigravity-oauth-token"))
	if *calls != 1 || strings.Contains(token, "CACHED_SHORT") || !strings.Contains(token, "OWNER_ACCESS_NEW") {
		t.Fatalf("renewals %d, lease %s", *calls, token)
	}
	// A fresh cache is served from the owner's login with the cached access.
	_, dir2 := leaseLaunch(t)
	agyOwnerToken(t, "OWNER_ACCESS_OLD", real.Add(10*time.Minute))
	agyRenewed = &agyRenewal{access: "CACHED_FRESH", tokenType: "Bearer", expiry: real.Add(50 * time.Minute).Format(time.RFC3339Nano), source: sha256.Sum256([]byte("OWNER_REFRESH"))}
	if _, err := agyLease(context.Background(), testLeaseDir(t, dir2), l, nil, nil, real); err != nil || *calls != 1 {
		t.Fatalf("cache hit: %v, renewals %d", err, *calls)
	}
	token = readJSONFile(t, filepath.Join(dir2, "antigravity-cli", "antigravity-oauth-token"))
	if !strings.Contains(token, "CACHED_FRESH") || strings.Contains(token, "OWNER_REFRESH") || !strings.Contains(token, `"refresh_token":""`) {
		t.Fatal(token)
	}
}

// approvalReq is a session/request_permission with id "1"; mutate edits its
// params before encoding.
func approvalReq(mutate func(p map[string]any)) string {
	args := map[string]any{"ServerName": "mellanni", "ToolName": "search", "Arguments": map[string]any{"q": "x"}}
	raw := map[string]any{"ServerName": "mellanni", "ToolName": "search", "Arguments": map[string]any{"q": "x"}}
	p := map[string]any{"sessionId": fenceConv, "toolCall": map[string]any{"name": "call_mcp_tool", "args": args, "rawInput": raw, "status": "pending"},
		"options": []any{map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"}, map[string]any{"optionId": "deny", "name": "Deny", "kind": "reject_once"}}}
	if mutate != nil {
		mutate(p)
	}
	out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": "session/request_permission", "params": p})
	return string(out) + "\n"
}

func approvalReply(t *testing.T, in *fenceInput) string {
	t.Helper()
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, l := range in.lines {
		var reply struct {
			ID     string
			Result struct {
				Outcome struct{ Outcome, OptionID string }
			}
		}
		if json.Unmarshal(l, &reply) == nil && reply.ID == "1" {
			return reply.Result.Outcome.Outcome + ":" + reply.Result.Outcome.OptionID
		}
	}
	t.Fatalf("no reply in %s", in.methods())
	return ""
}

// Malformed or ambiguous MCP approvals are rejected and the turn needs a
// human; only an unambiguous call on the approved server is allowed. A
// well-formed request is answered reject_once; a malformed, duplicated or
// ambiguous one is cancelled, never read for a reject option either.
func TestAgyEmployeeMCPApprovalMalformed(t *testing.T) {
	tool := func(f func(tc map[string]any)) func(p map[string]any) {
		return func(p map[string]any) { f(p["toolCall"].(map[string]any)) }
	}
	const allow, reject, cancelled = "selected:allow", "selected:deny", "cancelled:"
	for _, c := range []struct {
		name, req, want string
	}{
		{"well formed", approvalReq(nil), allow},
		{"kind other", approvalReq(tool(func(tc map[string]any) { tc["kind"] = "other" })), allow},
		{"kind execute", approvalReq(tool(func(tc map[string]any) { tc["kind"] = "execute" })), allow},
		{"kind edit", approvalReq(tool(func(tc map[string]any) { tc["kind"] = "edit" })), reject},
		{"completed", approvalReq(tool(func(tc map[string]any) { tc["status"] = "completed" })), reject},
		{"conflicting arguments", approvalReq(tool(func(tc map[string]any) {
			tc["rawInput"].(map[string]any)["Arguments"] = map[string]any{"q": "y"}
		})), reject},
		{"conflicting tool", approvalReq(tool(func(tc map[string]any) { tc["rawInput"].(map[string]any)["ToolName"] = "delete" })), reject},
		{"extra field in rawInput", approvalReq(tool(func(tc map[string]any) { tc["rawInput"].(map[string]any)["Extra"] = "x" })), reject},
		{"extra field in args", approvalReq(tool(func(tc map[string]any) { tc["args"].(map[string]any)["Extra"] = "x" })), reject},
		{"inexact number", approvalReq(tool(func(tc map[string]any) {
			tc["args"].(map[string]any)["Arguments"] = map[string]any{"n": json.Number("9007199254740993")}
			tc["rawInput"].(map[string]any)["Arguments"] = map[string]any{"n": json.Number("9007199254740992")}
		})), reject},
		{"missing rawInput", approvalReq(tool(func(tc map[string]any) { delete(tc, "rawInput") })), reject},
		{"null rawInput", approvalReq(tool(func(tc map[string]any) { tc["rawInput"] = nil })), reject},
		{"list_resources", approvalReq(tool(func(tc map[string]any) { tc["name"] = "list_resources" })), reject},
		{"read_resource", approvalReq(tool(func(tc map[string]any) { tc["name"] = "read_resource" })), reject},
		{"two allow_once", approvalReq(func(p map[string]any) {
			p["options"] = append(p["options"].([]any), map[string]any{"optionId": "allow2", "kind": "allow_once"})
		}), reject},
		{"no allow_once", approvalReq(func(p map[string]any) {
			p["options"] = []any{map[string]any{"optionId": "deny", "kind": "reject_once"}}
		}), reject},
		{"allow id shared", approvalReq(func(p map[string]any) {
			p["options"] = []any{map[string]any{"optionId": "x", "kind": "allow_once"}, map[string]any{"optionId": "x", "kind": "reject_once"}}
		}), cancelled},
		{"refused, two reject_once", approvalReq(func(p map[string]any) {
			p["toolCall"].(map[string]any)["kind"] = "edit"
			p["options"] = append(p["options"].([]any), map[string]any{"optionId": "deny2", "kind": "reject_once"})
		}), cancelled},
		{"options not a list", approvalReq(func(p map[string]any) { p["options"] = map[string]any{"optionId": "deny", "kind": "reject_once"} }), cancelled},
		{"option id not a string", approvalReq(func(p map[string]any) {
			p["options"] = []any{map[string]any{"optionId": "allow", "kind": "allow_once"}, map[string]any{"optionId": 7, "kind": "reject_once"}}
		}), cancelled},
		{"upper-case option key", strings.Replace(approvalReq(nil), `"kind":"reject_once","name":"Deny","optionId":"deny"`, `"kind":"reject_once","name":"Deny","OPTIONID":"deny"`, 1), cancelled},
		{"upper-case session key", strings.Replace(approvalReq(nil), `"sessionId"`, `"SESSIONID"`, 1), cancelled},
		{"duplicate server key", strings.Replace(approvalReq(nil), `"args":{"Arguments":{"q":"x"},"ServerName":"mellanni"`, `"args":{"Arguments":{"q":"x"},"ServerName":"t3","ServerName":"mellanni"`, 1), cancelled},
		{"duplicate tool name", strings.Replace(approvalReq(nil), `"name":"call_mcp_tool"`, `"name":"run_command","name":"call_mcp_tool"`, 1), cancelled},
		{"case-twin nested key", strings.Replace(approvalReq(nil), `"Arguments":{"q":"x"}`, `"Arguments":{"q":"x","Q":"y"}`, 1), cancelled},
		// encoding/json folds ſ (U+017F) to S: one key to Go, two to agy.
		{"unicode fold-twin server key", strings.Replace(approvalReq(nil), `"args":{"Arguments":{"q":"x"},"ServerName":"mellanni"`, `"args":{"Arguments":{"q":"x"},"ServerName":"mellanni","ſerverName":"t3"`, 1), cancelled},
		{"kelvin fold-twin key", strings.Replace(approvalReq(nil), `"kind":"reject_once"`, `"kind":"reject_once","Kind":"allow_once"`, 1), cancelled},
		// Envelope validation: duplicate or case-aliased top-level keys must
		// never reach allow_once or reject_once.
		{"duplicate envelope method", strings.Replace(approvalReq(nil), `"method":"session/request_permission"`, `"method":"other","method":"session/request_permission"`, 1), cancelled},
		{"case-aliased envelope method", strings.Replace(approvalReq(nil), `"method":"session/request_permission"`, `"METHOD":"session/request_permission"`, 1), cancelled},
		{"case-aliased envelope params", strings.Replace(approvalReq(nil), `"params":{`, `"PARAMS":{`, 1), cancelled},
		// Rejection path requires matching sessionId and a toolCall object.
		{"missing sessionId on reject", approvalReq(func(p map[string]any) { delete(p, "sessionId"); p["toolCall"].(map[string]any)["kind"] = "edit" }), cancelled},
		{"wrong sessionId on reject", approvalReq(func(p map[string]any) { p["sessionId"] = "other-conv"; p["toolCall"].(map[string]any)["kind"] = "edit" }), cancelled},
		{"missing toolCall on reject", approvalReq(func(p map[string]any) { delete(p, "toolCall") }), cancelled},
		{"null toolCall on reject", approvalReq(func(p map[string]any) { p["toolCall"] = nil }), cancelled},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.want != allow && c.req == approvalReq(nil) {
				t.Fatal("fixture mutation did not apply")
			}
			in := &fenceInput{}
			b := attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, fenceConv, true, true)
			b.approvedMCP = []string{"mellanni"}
			b.begin()
			b.writes.Wait()
			b.Write([]byte(c.req))
			b.writes.Wait()
			got, o := approvalReply(t, in), b.outcome()
			if got != c.want {
				t.Fatalf("reply %s, want %s", got, c.want)
			}
			if c.want == allow {
				if o.human != "" || !o.approved {
					t.Fatalf("outcome %+v", o)
				}
				return
			}
			if o.human == "" || o.approved {
				t.Fatalf("outcome %+v", o)
			}
		})
	}
}

// Keys equal under encoding/json's Unicode folding are duplicates, at any
// depth, in the guard as in the bridge.
func TestJSONDuplicateKeysUnicodeFold(t *testing.T) {
	for raw, dup := range map[string]bool{
		`{"ServerName":"a","ſerverName":"b"}`: true,
		`{"a":{"kind":"x","Kind":"y"}}`:       true,
		`{"a":[{"Ab":1,"aB":2}]}`:             true,
		`{"ServerName":"a","ToolName":"b"}`:   false,
		`{"a":{"k":1},"b":{"k":2}}`:           false,
		`{"a":1`:                              true,
	} {
		if jsonDuplicateKeys([]byte(raw)) != dup {
			t.Errorf("%s: want duplicate %v", raw, dup)
		}
	}
	if jsonFoldKey("ſerverName") != jsonFoldKey("ServerName") || jsonFoldKey("K") != jsonFoldKey("k") || jsonFoldKey("a") == jsonFoldKey("b") {
		t.Fatal("fold key")
	}
	// The guard denies a call whose server key has a fold twin.
	t.Setenv("HEIMDALL_EMPLOYEE_MCP", `["mellanni"]`)
	in := `{"hookEventName":"PreToolUse","toolCall":{"name":"call_mcp_tool","args":{"ServerName":"mellanni","ſerverName":"t3","ToolName":"search"}}}`
	if got := agyGuard(t, in); got != "deny" {
		t.Fatal("fold-twin server key allowed:", got)
	}
	if got := agyGuard(t, strings.Replace(in, `,"ſerverName":"t3"`, "", 1)); got != "allow" {
		t.Fatal("well-formed call denied:", got)
	}
	// Exact keys: a lone upper-case variant is not the field.
	if got := agyGuard(t, strings.Replace(strings.Replace(in, `,"ſerverName":"t3"`, "", 1), `"toolCall"`, `"TOOLCALL"`, 1)); got != "deny" {
		t.Fatal("case-variant toolCall key allowed:", got)
	}
}

// A secret straddling the 200-byte clip is redacted before the cut: no
// part of it survives in a failure text.
func TestStderrTailRedactsBeforeClip(t *testing.T) {
	secret := "SECRETTOKEN-0123456789abcdefghij"
	stderr := strings.Repeat("x", 190) + secret + strings.Repeat("y", 100)
	got := stderrTail(stderr, []string{secret})
	for n := 4; n <= len(secret); n++ {
		if strings.Contains(got, secret[:n]) {
			t.Fatalf("secret prefix %q survived: %q", secret[:n], got)
		}
	}
	if len(got) > 200 || !strings.HasPrefix(got, strings.Repeat("x", 190)) {
		t.Fatal(got)
	}
	if strings.Contains(stderrTail(strings.Repeat("x", 180)+" Bearer "+secret, nil), "SECRETTOKEN") {
		t.Fatal("bearer survived")
	}
}

// Real employee AGY runs through the Landlock launcher; owners, other
// engines and synthetic test leases do not; no launcher refuses the start.
func TestNativeCommandSandboxesEmployeeAgy(t *testing.T) {
	old := employeeHookBinary
	t.Cleanup(func() { employeeHookBinary = old })
	employeeHookBinary = func() (string, error) { return "/opt/heimdall/heimdall", nil }
	spec := Spec{Harness: "agy", Caller: employeeCaller, Launch: Launch{Path: "/usr/local/bin/agy"}}
	path, args, err := nativeCommand(spec, []string{"acp", "--sandbox"})
	if err != nil || path != "/opt/heimdall/heimdall" || strings.Join(args, " ") != "hook agy-sandbox -- /usr/local/bin/agy acp --sandbox" {
		t.Fatal(path, args, err)
	}
	for _, other := range []Spec{
		{Harness: "agy", Caller: Caller{Role: core.RoleOwner}, Launch: spec.Launch},
		{Harness: "claude", Caller: employeeCaller, Launch: Launch{Path: "/usr/bin/claude"}},
	} {
		if path, args, _ := nativeCommand(other, []string{"x"}); path != other.Launch.Path || strings.Join(args, " ") != "x" {
			t.Fatal(other.Harness, path, args)
		}
	}
	employeeHookBinary = func() (string, error) { return "", errors.New("no executable") }
	if _, _, err := nativeCommand(spec, nil); err == nil {
		t.Fatal("employee AGY started without its sandbox")
	}
}

// No approval before this request's prompt is out: a permission asked
// while a cold session/resume (or session/new) is pending is rejected.
func TestAgyEmployeeNoApprovalBeforePrompt(t *testing.T) {
	in := &fenceInput{}
	b := attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, fenceConv, true, false)
	b.approvedMCP = []string{"mellanni"}
	b.begin()
	b.mu.Lock()
	initID := b.initID
	b.mu.Unlock()
	b.Write([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{}}}}}`+"\n", initID)))
	b.writes.Wait()
	if m := in.methods(); !slices.Contains(m, "session/resume") || slices.Contains(m, "session/prompt") {
		t.Fatal(m)
	}
	b.Write([]byte(approvalReq(nil)))
	b.writes.Wait()
	if got, o := approvalReply(t, in), b.outcome(); got != "selected:deny" || o.human == "" || o.approved {
		t.Fatalf("reply %s outcome %+v", got, o)
	}
}

// An approval marks the turn ready (the side-effect boundary) before the
// allow_once leaves: no fallback may re-run an allowed call elsewhere.
func TestAgyEmployeeApprovalReadyFirst(t *testing.T) {
	in := &fenceInput{}
	b := attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, fenceConv, true, true)
	b.approvedMCP = []string{"mellanni"}
	b.begin()
	b.writes.Wait()
	select {
	case <-b.readyCh():
		t.Fatal("ready before any update")
	default:
	}
	in.block, in.entered, in.release = `"optionId":"allow"`, make(chan struct{}), make(chan struct{})
	go b.Write([]byte(approvalReq(nil)))
	<-in.entered // the allow_once is being written, not yet out
	select {
	case <-b.readyCh():
	default:
		t.Fatal("allow_once written before the turn was marked ready")
	}
	close(in.release)
	b.writes.Wait()
	if got := approvalReply(t, in); got != "selected:allow" {
		t.Fatal(got)
	}
}

// An employee AGY conversation dies with its lease: the result names no
// session to resume, and agy's error text never carries a bearer.
func TestAgyEmployeeEphemeralAndRedacted(t *testing.T) {
	in := &fenceInput{}
	b := attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, "", false, false)
	b.mcpServers, b.approvedMCP = agyMCPServers(engineServers), serverNames(engineServers)
	b.ephemeral, b.secrets = true, serverTokens(engineServers)
	agyHandshake(t, b, in)
	b.mu.Lock()
	prompt := b.prompts[0]
	b.mu.Unlock()
	b.Write([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":"MCP mellanni failed: Authorization: Bearer CALLER_ACCESS_M (header Bearer eyJhbGciOi.x-y_z) raw CALLER_ACCESS_M"}}`+"\n", prompt)))
	o := b.outcome()
	if o.session != "" {
		t.Fatalf("employee session %q kept", o.session)
	}
	if o.failure == "" || strings.Contains(o.failure, "CALLER_ACCESS_M") || strings.Contains(o.failure, "eyJhbGciOi") {
		t.Fatalf("failure %q", o.failure)
	}
	if !strings.Contains(o.failure, "Bearer [redacted]") {
		t.Fatalf("failure %q", o.failure)
	}
	// Owners keep theirs.
	in = &fenceInput{}
	b = attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, "", false, false)
	agyHandshake(t, b, in)
	if o := b.outcome(); o.session != fenceConv {
		t.Fatalf("owner session %q", o.session)
	}
}

func TestRedactBearers(t *testing.T) {
	for in, want := range map[string]string{
		`Authorization: Bearer abc.def-ghi`:   `Authorization: Bearer [redacted]`,
		`{"value":"bearer  tok_123=="}`:       `{"value":"Bearer [redacted]"}`,
		`raw SECRETTOKEN123 and Bearer%20xyz`: `raw [redacted] and Bearer [redacted]`,
		`nothing secret here`:                 `nothing secret here`,
		`unbearer abc`:                        `unbearer abc`,
	} {
		if got := redactBearers(in, []string{"SECRETTOKEN123", "short"}); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// AgySandboxTestMain runs this test binary's helper modes for
// TestAgySandboxConfines (called first from TestMain): "wrap" confines
// itself with AgySandbox and execs this binary again as "probe", which
// tries reads and writes inside the ruleset and runs the guard ("guard")
// as its own child.
func AgySandboxTestMain() {
	switch os.Getenv("HEIMDALL_TEST_AGY_SANDBOX") {
	case "wrap":
		os.Setenv("HEIMDALL_TEST_AGY_SANDBOX", "probe")
		exe, err := os.Executable()
		if err == nil {
			err = AgySandbox([]string{exe})
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	case "probe":
		agySandboxProbe()
		os.Exit(0)
	case "guard":
		AgyEmployeeGuard(os.Stdin, os.Stdout)
		os.Exit(0)
	}
}

func agySandboxProbe() {
	lease, turn, sibling := os.Getenv("HEIMDALL_AGY_LEASE"), os.Getenv("HEIMDALL_TURN_DIR"), os.Getenv("HEIMDALL_TEST_SIBLING")
	result := map[string]string{}
	try := func(name string, err error) {
		switch {
		case err == nil:
			result[name] = "ok"
		case errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM):
			result[name] = "denied"
		default:
			result[name] = err.Error()
		}
	}
	read := func(p string) error { _, err := os.ReadFile(p); return err }
	try("sibling lease", read(sibling))
	try("symlink escape", read(filepath.Join(turn, "escape")))
	try("proc 1", read("/proc/1/cmdline"))
	try("own proc", read("/proc/self/status"))
	try("owner home", func() error { _, err := os.ReadDir("/root"); return err }())
	f, err := os.OpenFile(filepath.Join(lease, "config", "settings.json"), os.O_WRONLY, 0)
	if err == nil {
		f.Close()
	}
	try("config write", err)
	try("config read", read(filepath.Join(lease, "config", "settings.json")))
	try("turn read", read(filepath.Join(turn, "file")))
	try("turn truncate", os.Truncate(filepath.Join(turn, "file"), 0))
	try("app write", os.WriteFile(filepath.Join(lease, agyAppDir, "new"), []byte("x"), 0600))
	try("tmp write", os.WriteFile(filepath.Join(lease, "tmp", "new"), []byte("x"), 0600))
	exe, _ := os.Executable()
	for name, path := range map[string]string{"guard turn": filepath.Join(turn, "file"), "guard sibling": sibling} {
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(), "HEIMDALL_TEST_AGY_SANDBOX=guard")
		cmd.Stdin = strings.NewReader(agyHook("read_file", map[string]any{"Path": path}))
		out, err := cmd.Output()
		var d struct{ Decision string }
		if err == nil {
			err = json.Unmarshal(out, &d)
		}
		result[name] = d.Decision
		if err != nil {
			result[name] = err.Error()
		}
	}
	json.NewEncoder(os.Stdout).Encode(result)
}

// Employee AGY's Landlock ruleset, applied for real to a subprocess: the
// kernel denies another lease, a symlink out of the turn, other processes'
// /proc, the owner's home and writes to the immutable config, and allows
// the turn, the app data, tmp, and running the guard inside it.
func TestAgySandboxConfines(t *testing.T) {
	root := t.TempDir()
	lease, turn := filepath.Join(root, "lease"), filepath.Join(root, "turn")
	for _, d := range []string{filepath.Join(lease, "config"), filepath.Join(lease, agyAppDir), filepath.Join(lease, "tmp"), turn, filepath.Join(root, "sibling", agyAppDir)} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	sibling := filepath.Join(root, "sibling", agyAppDir, "antigravity-oauth-token")
	os.WriteFile(sibling, []byte("SIBLING_SECRET"), 0600)
	os.WriteFile(filepath.Join(lease, "config", "settings.json"), []byte("{}"), 0600)
	os.WriteFile(filepath.Join(turn, "file"), []byte("TURN"), 0600)
	os.Symlink(sibling, filepath.Join(turn, "escape"))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), "HEIMDALL_TEST_AGY_SANDBOX=wrap", "HEIMDALL_AGY_LEASE="+lease, "HEIMDALL_TURN_DIR="+turn, "HEIMDALL_TEST_SIBLING="+sibling)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if strings.Contains(stderr.String(), "Landlock unavailable") || strings.Contains(stderr.String(), "Landlock is required") {
			t.Skip(stderr.String())
		}
		t.Fatalf("%v: %s", err, stderr.String())
	}
	var got map[string]string
	if err = json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s %s", err, out, stderr.String())
	}
	for check, want := range map[string]string{
		"sibling lease": "denied", "symlink escape": "denied", "proc 1": "denied", "owner home": "denied", "config write": "denied",
		"turn truncate": "denied",
		"own proc":      "ok", "config read": "ok", "turn read": "ok", "app write": "ok", "tmp write": "ok",
		"guard turn": "allow", "guard sibling": "deny",
	} {
		if got[check] != want {
			t.Errorf("%s: %q, want %q", check, got[check], want)
		}
	}
	// Without its lease, or with a relative one, it never runs agy.
	for _, env := range [][]string{{"HEIMDALL_AGY_LEASE="}, {"HEIMDALL_AGY_LEASE=lease"}, {"HEIMDALL_TURN_DIR=/"}} {
		cmd := exec.Command(exe)
		cmd.Env = append(append(os.Environ(), "HEIMDALL_TEST_AGY_SANDBOX=wrap", "HEIMDALL_AGY_LEASE="+lease, "HEIMDALL_TURN_DIR="+turn), env...)
		if out, err := cmd.Output(); err == nil || len(out) != 0 {
			t.Errorf("%v: ran (%v) %s", env, err, out)
		}
	}
}
