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
		"pi":     {"--no-extensions", "builtin:mcp", "--no-builtin-tools", "--tools|read,mcp__mellanni__*"},
		"claude": {"--restricted", "Read(//root/**)", `"onFailure":"block"`, "Skill,Read,WebSearch", "--strict-mcp-config", `"disableSkillShellExecution":true`, `"autoMemoryEnabled":false`, "--permission-mode|dontAsk"},
		"codex":  {`default_permissions="employee"`, `approval_policy="never"`, `features.shell_tool=false`, "--disable|hooks", "--disable|memories", "--disable|apps"},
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
		t.Fatal("employee AGY launched without its lease")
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

func TestCodexEmployeeFilesystemReadOnly(t *testing.T) {
	home := "/var/lib/heimdall-employee"
	turn := home + "/.local/state/heimdall/turns/7-abcd"
	for _, dir := range []string{turn, home} {
		args, err := employeeArgs("codex", Launch{Home: home, Dir: dir}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		fs := codexProfileFS(t, args)
		if fs[SharedRoot] != "read" || fs[home] != "" {
			t.Fatal("shared instructions or home isolation missing", fs)
		}
		if dir == turn && fs[turn] != "read" {
			t.Fatal("turn files are not readable", fs)
		}
		if len(fs) != map[bool]int{true: 2, false: 1}[dir == turn] {
			t.Fatal("unexpected filesystem grants", fs)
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
