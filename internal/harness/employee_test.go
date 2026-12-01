package harness

import (
	"bytes"
	"github.com/misunders2d/heimdall/internal/core"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestEmployeeLaunchPolicy(t *testing.T) {
	l := Launch{Home: "/home/employee", Dir: "/home/employee/turn"}
	for name, wants := range map[string][]string{
		"pi":     {"--no-extensions", "builtin:mcp", "--no-builtin-tools", "--tools|read,google_*,employee_mcp_status,mcp__mellanni__*,mcp__linear__*"},
		"claude": {"--restricted", "Read(//root/**)", `"onFailure":"block"`, "Skill,Read,WebSearch", "--strict-mcp-config", `"disableSkillShellExecution":true`, `"autoMemoryEnabled":false`, "--permission-mode|dontAsk"},
		"codex":  {`default_permissions="employee"`, `approval_policy="never"`, `"/home/employee/.codex"="deny"`, "--disable|hooks", "--disable|memories", "--disable|apps"},
	} {
		args, e := employeeArgs(name, l, nil, "")
		if e != nil {
			t.Fatal(e)
		}
		got := strings.Join(args, "|")
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s missing %s", name, want)
			}
		}
	}
	if _, e := employeeArgs("agy", l, nil, ""); e == nil {
		t.Fatal("employee AGY enabled")
	}
	env := employeeEnv([]string{"MEMENTO_PROCESSING=0"}, Caller{Role: core.RoleEmployee, Capabilities: []string{"scheduler"}}, nil)
	if envValue(env, "MEMENTO_PROCESSING") != "1" || envValue(env, "PI_RESTRICTED_EXTERNAL_USER") != "1" {
		t.Fatal(env)
	}
	// Owner launch environment stays untouched.
	if got := employeeEnv([]string{"MEMENTO_PROCESSING=0"}, Caller{Role: core.RoleOwner}, nil); got[0] != "MEMENTO_PROCESSING=0" {
		t.Fatal(got)
	}
}

// codexProfileFS reads the filesystem table back out of employee Codex argv.
func codexProfileFS(t *testing.T, args []string) map[string]string {
	t.Helper()
	const prefix = "permissions.employee={network={enabled=false},filesystem={"
	for _, a := range args {
		body, ok := strings.CutPrefix(a, prefix)
		if !ok {
			continue
		}
		body = strings.TrimSuffix(body, "}}")
		fs := map[string]string{}
		for _, kv := range strings.Split(body, ",") {
			k, v, ok := strings.Cut(kv, "=")
			path, e1 := strconv.Unquote(k)
			mode, e2 := strconv.Unquote(v)
			if !ok || e1 != nil || e2 != nil {
				t.Fatalf("bad entry %q", kv)
			}
			fs[path] = mode
		}
		return fs
	}
	t.Fatalf("no filesystem profile in %q", args)
	return nil
}

// codexAccess mirrors Codex's restricted matcher (resolve_access,
// rust-v0.172.0): the deepest entry covering the path wins, none means deny.
// `:minimal` stands for Codex's Linux platform default read roots
// (LINUX_PLATFORM_DEFAULT_READ_ROOTS), mounted by their logical paths.
func codexAccess(fs map[string]string, path string) string {
	entries := map[string]string{}
	for p, mode := range fs {
		if p == ":minimal" {
			for _, root := range []string{"/bin", "/sbin", "/usr", "/etc", "/lib", "/lib64"} {
				if _, explicit := fs[root]; !explicit {
					entries[root] = mode
				}
			}
			continue
		}
		entries[p] = mode
	}
	best, access := "", "deny"
	for p, mode := range entries {
		if (path == p || pathUnder(path, p)) && len(p) > len(best) {
			best, access = p, mode
		}
	}
	return access
}

func TestCodexEmployeeFilesystemMasks(t *testing.T) {
	home := "/var/lib/heimdall-employee"
	lease := home + "/.heimdall/turn-agents/codex-123"
	turn := home + "/.local/state/heimdall/turns/7-abcd"
	for _, dir := range []string{turn, home} { // home: a launch without a turn directory
		args, err := employeeArgs("codex", Launch{Home: home, Dir: dir}, nil, lease)
		if err != nil {
			t.Fatal(err)
		}
		fs := codexProfileFS(t, args)
		// bwrap masks a denied directory read-only before any entry below it:
		// a nested entry would need a mount point there (MEL-846) or be hidden.
		for d, mode := range fs {
			if mode != "deny" {
				continue
			}
			for p := range fs {
				if pathUnder(p, d) {
					t.Errorf("dir=%s: %s (%s) nested under denied %s", dir, p, fs[p], d)
				}
			}
		}
		// MEL-846: explicit read roots are canonicalized by Codex, so the
		// symlinked /bin and /lib64 of a merged-/usr host vanished and no
		// shell could start. System files come only from `:minimal`.
		if fs[":minimal"] != "read" {
			t.Errorf("dir=%s: no :minimal platform read roots", dir)
		}
		for _, p := range []string{"/usr", "/bin", "/lib", "/lib64", "/etc", "/etc/ld.so.cache"} {
			if _, ok := fs[p]; ok {
				t.Errorf("dir=%s: explicit system read root %s (canonicalized away on merged-/usr hosts)", dir, p)
			}
		}
		for _, d := range []string{"/root", "/proc", "/sys", "/etc/heimdall", home + "/.codex", home + "/.claude", home + "/.pi", home + "/.gemini", home + "/.omp", home + "/.local/state/heimdall/sessions", home + "/.heimdall/turn-agents"} {
			if fs[d] != "deny" {
				t.Errorf("dir=%s: %s not masked: %q", dir, d, fs[d])
			}
		}
		denied := []string{"/root/.codex/auth.json", "/root/.claude/.credentials.json", "/proc/1/environ", "/sys/kernel",
			lease + "/auth.json", lease + "/mcp.json", home + "/.heimdall/turn-agents/claude-9/.credentials.json",
			home + "/.codex/auth.json", home + "/.codex/sessions/2026/x.jsonl", home + "/.claude/projects/x.jsonl",
			home + "/.pi/agent/auth.json", home + "/.pi/turn-agents/x/auth.json", home + "/.omp/agent/agent.db",
			home + "/.local/state/heimdall/sessions/x", "/etc/heimdall/config.json"}
		if dir == turn {
			denied = append(denied, home, home+"/.local/state/heimdall/probe-outside.txt", home+"/.local/state/heimdall/turns/8-other/f")
		}
		for _, p := range denied {
			if got := codexAccess(fs, p); got != "deny" {
				t.Errorf("dir=%s: %s readable (%s)", dir, p, got)
			}
		}
		for _, p := range []string{dir + "/probe-note.txt", SharedRoot + "/AGENTS.md", "/usr/bin/bash", "/bin/sh", "/lib64/ld-linux-x86-64.so.2", "/etc/ld.so.cache"} {
			if got := codexAccess(fs, p); got != "read" {
				t.Errorf("dir=%s: %s not readable (%s)", dir, p, got)
			}
		}
		for p, mode := range fs {
			if !strings.HasPrefix(p, "/") && p != ":minimal" {
				t.Errorf("%s: not an absolute path or :minimal", p)
			}
			if mode != "read" && mode != "deny" {
				t.Errorf("%s=%s", p, mode)
			}
		}
	}
}

func TestEmployeeReaderSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "auth.json")
	if e := os.WriteFile(outside, []byte("synthetic"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(outside, filepath.Join(root, "link")); e != nil {
		t.Fatal(e)
	}
	if ReadWithin(filepath.Join(root, "link"), root) {
		t.Fatal("symlink escaped")
	}
	t.Setenv("HEIMDALL_TURN_DIR", root)
	for _, input := range []string{`{}`, `{"tool_name":"Bash"}`, `{"tool_name":"Read","tool_input":{"file_path":"` + outside + `"}}`} {
		var out bytes.Buffer
		if e := EmployeeGuard(strings.NewReader(input), &out); e != nil {
			t.Fatal(e)
		}
		if !strings.Contains(out.String(), `"permissionDecision":"deny"`) {
			t.Fatal(out.String())
		}
	}
}
