package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// Opt-in, auth-free parser checks. Never reads a real harness home or runs a model.
func TestNativeEmployeeCodexConfig(t *testing.T) {
	bin := os.Getenv("HEIMDALL_TEST_CODEX")
	if bin == "" {
		t.Skip("set HEIMDALL_TEST_CODEX for installed-binary validation")
	}
	home := t.TempDir()
	l := Launch{Home: home, Dir: filepath.Join(home, "turn")}
	if err := os.Mkdir(l.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(`[mcp_servers."synthetic.owner"]
url="https://disabled.invalid/mcp"
`), 0600); err != nil {
		t.Fatal(err)
	}
	l.Path = bin
	l.Env = []string{"HOME=" + home, "CODEX_HOME=" + home, "PATH=/usr/bin:/bin"}
	args, err := employeeArgs("codex", l, engineServers[:1], "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	disabled, err := employeeCodexMCPArgs(ctx, l, engineServers[:1])
	if err != nil {
		t.Fatal(err)
	}
	args = append(args, disabled...)
	cmd := exec.CommandContext(ctx, bin, append([]string{"app-server", "--print-startup-config"}, args...)...)
	cmd.Dir = l.Dir
	cmd.Env = []string{"HOME=" + home, "CODEX_HOME=" + home, "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(string(out), `"appServerVersion":"`) {
		t.Fatal(string(out))
	}
	features := exec.CommandContext(ctx, bin, "features", "list")
	features.Env = cmd.Env
	features.Dir = l.Dir
	out, err = features.Output()
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range args {
		if a == "--disable" && !strings.Contains(string(out), args[i+1]+" ") {
			t.Errorf("unknown feature %s", args[i+1])
		}
	}
	catalog := exec.CommandContext(ctx, bin, append([]string{"mcp", "list", "--json"}, disabled...)...)
	catalog.Env = append(l.Env, "EMPLOYEE_MCP_TOKEN_MELLANNI=SYNTHETIC")
	catalog.Dir = l.Dir
	raw, err := catalog.Output()
	if err != nil {
		t.Fatal(err)
	}
	var servers []struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}
	if err = json.Unmarshal(raw, &servers); err != nil {
		t.Fatal(err)
	}
	found, approved := false, false
	for _, server := range servers {
		if server.Name == "mellanni" {
			approved = server.Enabled
			continue
		}
		if server.Enabled {
			t.Fatalf("ambient MCP enabled: %s", server.Name)
		}
		if server.Name == "synthetic.owner" {
			found = true
		}
	}
	if !found || !approved {
		t.Fatal("synthetic MCP disappeared instead of disabling, or approved server not enabled")
	}
	t.Log("strict parser, disabled feature names and the approved server accepted")
}

func TestNativePiExplicitExtensionsOnly(t *testing.T) {
	bin := os.Getenv("HEIMDALL_TEST_PI")
	if bin == "" {
		t.Skip("set HEIMDALL_TEST_PI for installed-binary validation")
	}
	home := t.TempDir()
	agent := filepath.Join(home, "agent")
	if err := os.MkdirAll(filepath.Join(agent, "extensions"), 0700); err != nil {
		t.Fatal(err)
	}
	ambient := `console.log("UNSAFE_AMBIENT_EXTENSION_LOADED"); export default function(pi) {}`
	if err := os.WriteFile(filepath.Join(agent, "extensions", "memory.ts"), []byte(ambient), 0600); err != nil {
		t.Fatal(err)
	}
	explicit := filepath.Join(home, "guard.ts")
	if err := os.WriteFile(explicit, []byte(`console.log("EXPLICIT_GUARD_LOADED"); export default function(pi) {}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--offline", "--no-extensions", "--no-mcp", "-e", explicit, "--help")
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "PI_CODING_AGENT_DIR=" + agent, "PATH=/usr/bin:/bin:/root/.nvm/versions/node/v22.23.4/bin", "PI_TELEMETRY=0", "MEMENTO_PROCESSING=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if strings.Contains(string(out), "UNSAFE_AMBIENT_EXTENSION_LOADED") || !strings.Contains(string(out), "EXPLICIT_GUARD_LOADED") {
		t.Fatal(string(out))
	}
	t.Log("ambient memory extension skipped; explicit guard extension loaded")
}

// codexInventory lists the tools in a `codex debug prompt-input` rendering:
// top-level tools as namespace.name and code mode's nested tools (the
// "### `name`" sections of its exec tool) by name.
func codexInventory(raw []byte) ([]string, error) {
	var items []struct {
		Type  string            `json:"type"`
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	nested := regexp.MustCompile("(?m)^### `([^`]+)`")
	var out []string
	var walk func(prefix string, tools []json.RawMessage) error
	walk = func(prefix string, tools []json.RawMessage) error {
		for _, rawTool := range tools {
			var tool struct {
				Type, Name, Description string
				Tools                   []json.RawMessage
			}
			if err := json.Unmarshal(rawTool, &tool); err != nil {
				return err
			}
			if tool.Type == "namespace" {
				if err := walk(prefix+tool.Name+".", tool.Tools); err != nil {
					return err
				}
				continue
			}
			name := tool.Name
			if name == "" {
				name = tool.Type
			}
			out = append(out, prefix+name)
			for _, m := range nested.FindAllStringSubmatch(tool.Description, -1) {
				out = append(out, m[1])
			}
		}
		return nil
	}
	for _, item := range items {
		if item.Type == "additional_tools" {
			if err := walk("", item.Tools); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// The model-visible tool inventory of employee Codex, from the installed
// binary with the exact employee arguments, catalog lease included. Auth-free:
// prompt-input renders locally. Run as the employee uid on a hub-like layout
// it is the probe's deterministic tool check (MEL-846).
func TestNativeEmployeeCodexInventory(t *testing.T) {
	bin := os.Getenv("HEIMDALL_TEST_CODEX")
	if bin == "" {
		t.Skip("set HEIMDALL_TEST_CODEX for installed-binary validation")
	}
	l, lease := leaseLaunch(t)
	l.Path = bin
	env := []string{"HOME=" + l.Home, "CODEX_HOME=" + lease, "PATH=/usr/bin:/bin"}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	args, err := codexLeaseCatalog(ctx, lease, l, env)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := employeeArgs("codex", l, nil, lease)
	if err != nil {
		t.Fatal(err)
	}
	args = append(args, policy...)
	l.Env = env
	disabled, err := employeeCodexMCPArgs(ctx, l, nil)
	if err != nil {
		t.Fatal(err)
	}
	args = append(args, disabled...)
	// app-server (production) takes --strict-config; prompt-input does not.
	strict := exec.CommandContext(ctx, bin, append([]string{"app-server", "--print-startup-config"}, args...)...)
	strict.Dir, strict.Env = l.Dir, env
	if out, err := strict.CombinedOutput(); err != nil {
		t.Fatalf("strict config refused: %v: %s", err, out)
	}
	prompt := exec.CommandContext(ctx, bin, append(append([]string{"debug", "prompt-input"}, slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--strict-config" })...), "hi")...)
	prompt.Dir, prompt.Env = l.Dir, env
	raw, err := prompt.Output()
	if err != nil {
		t.Fatal(err)
	}
	tools, err := codexInventory(raw)
	if err != nil || len(tools) == 0 {
		t.Fatalf("no inventory: %v", err)
	}
	t.Logf("employee Codex tools: %s", strings.Join(tools, " "))
	if !slices.Contains(tools, "exec_command") {
		t.Error("exec_command missing: employee Codex cannot read through its sandbox")
	}
	write := regexp.MustCompile(`(?i)(apply_patch|^shell$|^bash$|write_file|edit|spawn_agent|^mcp__|memento|t3|slack|workspace|image_gen)`)
	for _, tool := range tools {
		if write.MatchString(tool) {
			t.Errorf("write, delegation or owner tool exposed: %s", tool)
		}
	}
}

// The exact employee Codex filesystem profile, enforced by the installed
// release's own sandbox (`codex sandbox`, the launcher exec_command uses):
// a shell starts, the turn and shared files read, writes fail, and owner,
// Heimdall and lease paths stay closed. Run as the employee uid on a hub-like
// layout (merged /usr, /lib64 a symlink) it is the probe's shell check
// (MEL-846). Auth-free.
func TestNativeEmployeeCodexSandbox(t *testing.T) {
	bin := os.Getenv("HEIMDALL_TEST_CODEX")
	if bin == "" {
		t.Skip("set HEIMDALL_TEST_CODEX for installed-binary validation")
	}
	// The sandbox re-executes the release inside itself: only the employee
	// layout's copy is readable there.
	if real, err := filepath.EvalSymlinks(bin); err != nil || !pathUnder(real, SharedRoot) {
		t.Skipf("HEIMDALL_TEST_CODEX is not the employee layout's release under %s (got %s); the probe runs this with %s/bin/codex", SharedRoot, real, SharedRoot)
	}
	l, lease := leaseLaunch(t)
	note := filepath.Join(l.Dir, "probe-note.txt")
	outside := filepath.Join(l.Home, ".local", "state", "heimdall", "outside.txt")
	leaseAuth := filepath.Join(lease, "auth.json")
	for path, text := range map[string]string{note: "TURN-NOTE-OK", outside: "OUTSIDE-NOTE", leaseAuth: "LEASE-SECRET"} {
		if err := os.WriteFile(path, []byte(text+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := employeeArgs("codex", l, nil, lease)
	if err != nil {
		t.Fatal(err)
	}
	var profile []string
	for i, a := range policy {
		if a == "-c" && (strings.HasPrefix(policy[i+1], "default_permissions=") || strings.HasPrefix(policy[i+1], "permissions.employee=")) {
			profile = append(profile, a, policy[i+1])
		}
	}
	if len(profile) != 4 {
		t.Fatalf("employee profile not found: %q", policy)
	}
	run := func(script string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, append(append([]string{"sandbox"}, profile...), "--", "/bin/sh", "-c", script)...)
		cmd.Dir = l.Dir
		cmd.Env = []string{"HOME=" + l.Home, "CODEX_HOME=" + lease, "PATH=/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run("cat probe-note.txt && head -c 1 " + SharedRoot + "/AGENTS.md >/dev/null"); err != nil || !strings.Contains(out, "TURN-NOTE-OK") {
		t.Fatalf("sandboxed read failed: %v: %s", err, out)
	}
	// Host files stay read-only. Codex builds the sandbox on an empty tmpfs
	// root, so a path that only exists as a mount parent there (the home,
	// /tmp) takes a write that vanishes with the sandbox; it must never
	// reach the host.
	for path, mustFail := range map[string]bool{filepath.Join(l.Dir, "written.txt"): true, SharedRoot + "/written.txt": true, filepath.Join(l.Home, "written.txt"): false, "/tmp/heimdall-employee-written.txt": false} {
		out, err := run("echo x > " + path + " && cat " + path)
		if mustFail && err == nil {
			t.Errorf("write to %s allowed: %s", path, out)
		}
		if _, err := os.Stat(path); err == nil {
			os.Remove(path)
			t.Errorf("write to %s reached the host", path)
		}
	}
	closed := []string{outside, leaseAuth, "/root/.codex/auth.json", "/root/owner-private.txt", "/etc/heimdall/config.json"}
	for _, path := range closed {
		out, err := run("cat " + path)
		if err == nil || strings.Contains(out, "OUTSIDE-NOTE") || strings.Contains(out, "LEASE-SECRET") {
			t.Errorf("%s readable: %s", path, out)
		}
		t.Logf("closed %s: %s", path, lastLine(out))
	}
	// /proc is the sandbox's own: a new PID namespace, so no host process
	// (this test's included) is visible there.
	out, err := run(fmt.Sprintf("test ! -e /proc/%d && tr '\\0' ' ' </proc/1/cmdline", os.Getpid()))
	if err != nil || !strings.Contains(out, "codex-linux-sandbox") {
		t.Errorf("host processes visible in the sandbox: %v: %s", err, out)
	}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}
