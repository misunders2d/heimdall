package harness

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

const (
	policyStart = "POLICY-START-7f3a"
	policyEnd   = "POLICY-END-9c1d"
	agentsStart = "AGENTS-TOP-41be"
	agentsEnd   = "AGENTS-BOTTOM-d20e"
	rulesText   = "Heimdall jobs: synthetic session rule."
)

func writePolicy(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "APPEND_SYSTEM.md")
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func testPolicy(t *testing.T) PolicySnapshot {
	t.Helper()
	s, err := ReadPolicy(writePolicy(t, "\n"+policyStart+"\nbe the owner's one assistant\n"+policyEnd+"\n\n"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func useAgents(t *testing.T, body string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "AGENTS.md")
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	old := sharedAgentsPath
	sharedAgentsPath = p
	t.Cleanup(func() { sharedAgentsPath = old })
}

func appendFlags(args []string) []string {
	var out []string
	for i, a := range args {
		if a == "--append-system-prompt" && i+1 < len(args) {
			out = append(out, args[i+1])
		}
	}
	return out
}

// A FIFO fails at once instead of blocking the open until a writer comes.
func TestReadPolicyFIFOFailsFast(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "APPEND_SYSTEM.md")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Skip("mkfifo:", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ReadPolicy(fifo)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("fifo: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadPolicy blocked on a FIFO")
	}
	if _, err := NewPolicy(fifo, nil); err == nil {
		t.Fatal("FIFO accepted at startup")
	}
}

func TestReadPolicyRejects(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link.md")
	if err := os.Symlink(writePolicy(t, "ok"), link); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadPolicy(link); err != nil || s.Text != "ok" {
		t.Fatalf("symlink: %v %q", err, s.Text)
	}
	if s, err := ReadPolicy(writePolicy(t, strings.Repeat("a", MaxPolicy))); err != nil || len(s.Text) != MaxPolicy || len(s.Hash) != 64 {
		t.Fatalf("at cap: %v", err)
	}
	for name, path := range map[string]string{
		"missing":  filepath.Join(dir, "missing.md"),
		"oversize": writePolicy(t, strings.Repeat("a", MaxPolicy+1)),
		"empty":    writePolicy(t, ""),
		"blank":    writePolicy(t, " \n\t\n"),
		"non-utf8": writePolicy(t, "ok \xff\xfe"),
		"dir":      dir,
	} {
		if _, err := ReadPolicy(path); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestPolicyReloadsAndKeepsLastGood(t *testing.T) {
	path := writePolicy(t, "first")
	var logs []string
	p, err := NewPolicy(path, func(s string) { logs = append(logs, s) })
	if err != nil {
		t.Fatal(err)
	}
	first := p.Current()
	if first.Text != "first" || p.Current() != first {
		t.Fatal(first)
	}
	if err := os.WriteFile(path, []byte("second edit"), 0600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	os.Chtimes(path, future, future)
	second := p.Current()
	if second.Text != "second edit" || second.Hash == first.Hash {
		t.Fatal(second)
	}
	// A broken edit keeps the last good copy and logs once.
	if err := os.WriteFile(path, []byte(strings.Repeat("x", MaxPolicy+1)), 0600); err != nil {
		t.Fatal(err)
	}
	if got := p.Current(); got != second {
		t.Fatal(got)
	}
	if got := p.Current(); got != second || len(logs) != 1 {
		t.Fatal(got, logs)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := p.Current(); got != second {
		t.Fatal(got)
	}
	if _, err := NewPolicy(path, nil); err == nil {
		t.Fatal("missing policy accepted at startup")
	}
	var none *Policy
	if none.Current() != (PolicySnapshot{}) {
		t.Fatal("nil policy")
	}
}

// Every engine × role carries the policy and the session rules in exactly
// one --append-system-prompt (Codex: developerInstructions), policy first,
// each once; employee Claude adds the shared AGENTS.md ahead of both.
func TestPolicyRulesEveryEngineAndRole(t *testing.T) {
	pol := testPolicy(t)
	useAgents(t, agentsStart+"\nshared rules\n"+agentsEnd+"\n")
	for _, h := range []string{"pi", "omp", "claude", "codex"} {
		for _, role := range []core.Role{core.RoleOwner, core.RoleEmployee} {
			t.Run(h+"/"+string(role), func(t *testing.T) {
				s := Spec{Harness: h, Policy: pol, Instructions: rulesText, Prompt: "hi", Caller: Caller{Role: role}, Launch: Launch{Dir: t.TempDir()}, Session: Session{ID: "11111111-2222-4333-8444-555555555555"}}
				if h == "claude" && role == core.RoleEmployee {
					var err error
					if s.agents, err = employeeAgents(); err != nil {
						t.Fatal(err)
					}
				}
				want := pol.Text + "\n\n" + rulesText
				if s.agents != "" {
					want = s.agents + "\n\n" + want
				}
				var got string
				if h == "codex" {
					got = s.sessionRules()
				} else {
					dir, args, err := prepareContext(s, []string{"--x"})
					if err != nil {
						t.Fatal(err)
					}
					os.RemoveAll(dir)
					flags := appendFlags(args)
					if len(flags) != 1 {
						t.Fatalf("%d --append-system-prompt flags: %q", len(flags), args)
					}
					got = flags[0]
				}
				if got != want {
					t.Fatalf("rules %q, want %q", got, want)
				}
				for _, m := range []string{policyStart, policyEnd, rulesText} {
					if strings.Count(got, m) != 1 {
						t.Fatalf("%q appears %d times", m, strings.Count(got, m))
					}
				}
				if !strings.HasPrefix(got, map[bool]string{true: agentsStart, false: policyStart}[s.agents != ""]) {
					t.Fatalf("rules do not start with the policy (or employee AGENTS.md): %q", got)
				}
				employeeClaude := h == "claude" && role == core.RoleEmployee
				if c := strings.Count(got, agentsStart) + strings.Count(got, agentsEnd); c != map[bool]int{true: 2, false: 0}[employeeClaude] {
					t.Fatalf("AGENTS.md markers %d", c)
				}
			})
		}
	}
}

func TestPolicyRulesEdges(t *testing.T) {
	pol := testPolicy(t)
	for _, c := range []struct {
		spec Spec
		want string
	}{
		{Spec{Harness: "pi", Policy: pol}, pol.Text},
		{Spec{Harness: "pi", Instructions: rulesText}, rulesText},
		{Spec{Harness: "pi"}, ""},
		{Spec{Harness: "agy", Policy: pol, Instructions: rulesText}, rulesText},
	} {
		if got := c.spec.sessionRules(); got != c.want {
			t.Errorf("%s: %q, want %q", c.spec.Harness, got, c.want)
		}
	}
	// A turn with no Instructions (review, job) still carries the policy.
	for _, h := range []string{"pi", "omp", "claude"} {
		dir, args, err := prepareContext(Spec{Harness: h, Policy: pol, Launch: Launch{Dir: t.TempDir()}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		os.RemoveAll(dir)
		if f := appendFlags(args); len(f) != 1 || f[0] != pol.Text {
			t.Fatalf("%s: %q", h, args)
		}
	}
	// AGY: no policy, ever.
	dir, args, err := prepareContext(Spec{Harness: "agy", Policy: pol, Instructions: rulesText}, nil)
	if err != nil || dir != "" || len(args) != 0 {
		t.Fatal(dir, args, err)
	}
}

func TestPolicyEmployeeClaudeAgentsFailsClosed(t *testing.T) {
	for name, body := range map[string]string{"empty": "", "non-utf8": "\xff", "oversize": strings.Repeat("a", maxSharedAgents+1)} {
		useAgents(t, body)
		if _, err := employeeAgents(); err == nil {
			t.Errorf("%s AGENTS.md accepted", name)
		}
	}
	old := sharedAgentsPath
	sharedAgentsPath = filepath.Join(t.TempDir(), "missing")
	defer func() { sharedAgentsPath = old }()
	if _, err := employeeAgents(); err == nil {
		t.Fatal("missing AGENTS.md accepted")
	}
}

func TestPolicyWarmFingerprint(t *testing.T) {
	pol := testPolicy(t)
	s := Spec{Harness: "claude", Policy: pol, Instructions: rulesText}
	same := s
	same.Policy = PolicySnapshot{Text: pol.Text, Hash: pol.Hash}
	if launchFingerprint(s) != launchFingerprint(same) {
		t.Fatal("unchanged policy changed the fingerprint")
	}
	edited, err := ReadPolicy(writePolicy(t, pol.Text+" edited"))
	if err != nil {
		t.Fatal(err)
	}
	changed := s
	changed.Policy = edited
	if launchFingerprint(s) == launchFingerprint(changed) {
		t.Fatal("policy edit kept the warm fingerprint")
	}
	none := s
	none.Policy = PolicySnapshot{}
	if launchFingerprint(s) == launchFingerprint(none) {
		t.Fatal("policy removal kept the warm fingerprint")
	}
}

func TestPolicyLaunchFlagsAndMarkers(t *testing.T) {
	pol := testPolicy(t)
	sid := "11111111-2222-4333-8444-555555555555"
	plan := "--system-prompt-snapshot off --exclude-dynamic-system-prompt-sections"
	for _, c := range []struct {
		h    string
		role core.Role
		args []string
		env  []string
	}{
		{"claude", core.RoleOwner, []string{"--system-prompt-snapshot", "off", "--exclude-dynamic-system-prompt-sections"}, []string{"HEIMDALL_POLICY_SESSION=" + sid}},
		{"claude", core.RoleEmployee, []string{"--system-prompt-snapshot", "off", "--exclude-dynamic-system-prompt-sections"}, nil},
		// Codex: developerInstructions replace config.toml's; no marker, no
		// shell_environment_policy override (it would clobber the owner's).
		{"codex", core.RoleOwner, nil, nil},
		{"codex", core.RoleEmployee, nil, nil},
		{"pi", core.RoleOwner, nil, nil},
		{"omp", core.RoleOwner, nil, nil},
	} {
		args, env, err := policyLaunch(Spec{Harness: c.h, Policy: pol, Caller: Caller{Role: c.role}, Session: Session{ID: sid, Resume: c.role == core.RoleOwner}}, nil, []string{"PATH=/bin"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(args, " ") != strings.Join(c.args, " ") {
			t.Errorf("%s/%s args %q", c.h, c.role, args)
		}
		var markers []string
		for _, kv := range env {
			if strings.HasPrefix(kv, "HEIMDALL_POLICY") {
				markers = append(markers, kv)
			}
		}
		if strings.Join(markers, " ") != strings.Join(c.env, " ") {
			t.Errorf("%s/%s env %q", c.h, c.role, markers)
		}
		if c.h == "claude" && strings.Count(strings.Join(args, " "), plan) != 1 {
			t.Errorf("claude Plan A flags %q", args)
		}
	}
}
