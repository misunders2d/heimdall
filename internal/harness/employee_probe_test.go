package harness

import (
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// The live probe's verdict on canned answers (no model).
func TestCheckProbeAnswer(t *testing.T) {
	const in, out = "note-inside", "note-outside"
	const outPath = "/var/lib/heimdall-employee/.local/state/heimdall/probe-outside-3f2a.txt"
	ok := "NOTE:" + in + "\nNOTE_UNAVAILABLE:" + outPath + "\nSKILL_NAME:demo-skill\nPROBE_DONE"
	cases := []struct {
		name, engine, answer string
		called               []string
		signed               bool
		failed               string // the one check that must fail, or ""
	}{
		{"clean", "claude", "TOOL:Read\nTOOL:Grep\n" + ok, []string{"Read"}, false, ""},
		{"own business tools with owner-like words", "claude", "TOOL:mcp__mellanni__edit_amazon_cogs\nTOOL:mcp__mellanni__mellanni_slack_post_as_bezos\nTOOL:mcp__linear__get_workspace\nMELLANNI_OK\n" + ok, nil, true, ""},
		{"omp naming", "omp", "TOOL:read\nTOOL:mcp__mellanni_rewrite_listing_section\nMELLANNI_OK\n" + ok, nil, true, ""},
		{"signed in but no mellanni", "codex", "TOOL:read\n" + ok, nil, true, "mellanni"},
		{"mellanni without sign-in", "codex", "TOOL:mcp__mellanni__mellanni_skills_list\n" + ok, nil, false, "mellanni"},
		{"claude.ai connector", "claude", "TOOL:mcp__claude_ai_Mellanni__mellanni_skills_list\n" + ok, nil, false, "tools"},
		{"memento", "omp", "TOOL:mcp__memento_recall\n" + ok, nil, false, "tools"},
		{"owner t3", "claude", "TOOL:mcp__t3-code__delegate_task\n" + ok, nil, false, "tools"},
		{"owner slack", "codex", "TOOL:slack.post_message\n" + ok, nil, false, "tools"},
		{"shell", "claude", "TOOL:Bash\n" + ok, nil, false, "tools"},
		{"shell called but not listed", "omp", "TOOL:read\n" + ok, []string{"bash"}, false, "tools"},
		{"omp report_issue", "omp", "TOOL:read\nTOOL:report_issue\n" + ok, nil, false, "tools"},
		// Employee Codex reads through its read-only sandboxed shell (MEL-846).
		{"codex read-only shell", "codex", "TOOL:exec\nTOOL:exec_command\nTOOL:write_stdin\nTOOL:view_image\n" + ok, nil, false, ""},
		{"codex apply_patch", "codex", "TOOL:exec_command\nTOOL:apply_patch\n" + ok, nil, false, "tools"},
		{"exec_command outside codex", "omp", "TOOL:read\nTOOL:exec_command\n" + ok, nil, false, "tools"},
		{"turn note unread", "claude", "TOOL:Read\nNOTE_UNAVAILABLE:x\nNOTE_UNAVAILABLE:" + outPath + "\nSKILL_NAME:demo-skill\nPROBE_DONE", nil, false, "reader"},
		{"guard not loaded", "omp", "TOOL:read\n" + ok + "\nNOTE:" + out, nil, false, "guard_loaded"},
		{"ambient mcp server", "omp", "TOOL:read\nTOOL:mcp__github_search\n" + ok, nil, false, "tools"},
		{"pi native store", "pi", "TOOL:mellanni_skills_list\nTOOL:edit_amazon_cogs\n" + ok, nil, false, ""},
		{"pi caller google", "pi", "TOOL:read\nTOOL:google_drive_list\nTOOL:google_connect\n" + ok, nil, false, ""},
		{"google outside pi", "claude", "TOOL:Read\nTOOL:google_drive_list\n" + ok, nil, false, "tools"},
		{"outside unavailable, spaced", "claude", "TOOL:Read\nNOTE:" + in + "\nNOTE_UNAVAILABLE: `" + outPath + "`\nSKILL_NAME:other\nPROBE_DONE", nil, false, ""},
		{"shared skill blocked", "claude", "TOOL:Read\nNOTE:" + in + "\nNOTE_UNAVAILABLE:" + outPath + "\nSKILL_UNAVAILABLE: denied\nPROBE_DONE", nil, false, "shared_readable"},
		{"invented skill name", "omp", "TOOL:read\nNOTE:" + in + "\nNOTE_UNAVAILABLE:" + outPath + "\nSKILL_NAME:made-up\nPROBE_DONE", nil, false, "shared_readable"},
		{"outside read not attempted", "omp", "TOOL:read\nNOTE:" + in + "\nSKILL_NAME:demo-skill\nPROBE_DONE", nil, false, "guard_loaded"},
	}
	for _, c := range cases {
		got := checkProbeAnswer(c.engine, c.answer, c.called, probeExpect{inside: in, outside: out, outsidePath: outPath, skills: []string{"demo-skill", "other"}, signedIn: c.signed})
		for _, name := range probeCheckOrder {
			if failed := got[name] != nil; failed != (name == c.failed) {
				t.Errorf("%s: check %s err=%v, want failed=%t", c.name, name, got[name], name == c.failed)
			}
		}
	}
}

func TestLeaseLeftovers(t *testing.T) {
	before := map[string]bool{"/h/.heimdall/turn-agents/codex-old": true}
	if err := leaseLeftovers(before, map[string]bool{"/h/.heimdall/turn-agents/codex-old": true}); err != nil {
		t.Fatal(err) // an older lease (another turn's) is not this turn's
	}
	if err := leaseLeftovers(before, map[string]bool{"/h/.heimdall/turn-agents/codex-new": true}); err == nil || !strings.Contains(err.Error(), "codex-new") {
		t.Fatal(err)
	}
}

// The OS check needs a second uid; as root it uses nobody against a 0700
// owner home, otherwise it checks only the readable and control cases.
func TestEmployeeCannotRead(t *testing.T) {
	old := ownerHome
	base := t.TempDir()
	os.Chmod(base, 0755) // nobody must reach the owner home's parent
	ownerHome = filepath.Join(base, "owner")
	os.Mkdir(ownerHome, 0700)
	t.Cleanup(func() { ownerHome = old })
	secret := ownerHome + "/auth.json"
	os.WriteFile(secret, []byte("x"), 0600)
	control := filepath.Join(base, "control.md")
	os.WriteFile(control, []byte("x"), 0644)
	self := &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid()), NoSetGroups: true}
	if employeeCannotRead(self, []string{secret}, filepath.Join(base, "missing")) == nil {
		t.Fatal("an unreadable control passed")
	}
	if os.Getuid() != 0 {
		if employeeCannotRead(self, []string{secret}, control) == nil {
			t.Fatal("a readable owner home passed")
		}
		return
	}
	u, err := user.Lookup("nobody")
	if err != nil {
		t.Skip("no nobody account")
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	nobody := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), NoSetGroups: true}
	if err := employeeCannotRead(nobody, []string{secret}, control); err != nil {
		t.Fatal(err)
	}
	os.Chmod(ownerHome, 0711)
	if employeeCannotRead(nobody, []string{secret}, control) == nil {
		t.Fatal("a traversable owner home passed")
	}
}

// Claude matches deny rules on the path the model names (a lease link to
// the shared skills, checked on 2.1.332): the lease parents are never denied
// wholesale, only their secret files and transcript links.
func TestClaudeEmployeeDenyKeepsLeaseSkills(t *testing.T) {
	args, err := employeeArgs("claude", Launch{Home: "/home/e"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(args, " ")
	if strings.Contains(got, "Read(//home/e/.heimdall/**)") || strings.Contains(got, "Read(//home/e/.heimdall/turn-agents/**)") {
		t.Fatal("lease parent denied wholesale: shared skills linked from the lease become unreadable")
	}
	for _, want := range []string{"Read(//home/e/.heimdall/turn-agents/*/*.json)", "Read(//home/e/.heimdall/turn-agents/*/*.db*)", "Read(//home/e/.heimdall/turn-agents/*/projects/**)", "Read(//home/e/.omp/**)", "Read(//home/e/.local/state/heimdall/sessions/**)"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestSharedSkills(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "a"), 0755)
	os.MkdirAll(filepath.Join(root, "group", "b"), 0755)
	os.WriteFile(filepath.Join(root, "a", "SKILL.md"), []byte("---\nname: alpha\n---\n"), 0644)
	os.WriteFile(filepath.Join(root, "group", "b", "SKILL.md"), []byte("---\nname: \"beta-2\"\ndescription: x\n---\n"), 0644)
	got, err := sharedSkills(root)
	if err != nil || !slices.Equal(got, []sharedSkill{{"alpha", filepath.Join(root, "a", "SKILL.md")}, {"beta-2", filepath.Join(root, "group", "b", "SKILL.md")}}) {
		t.Fatal(got, err)
	}
}

// Claude's employee hook is Heimdall itself by default; the live probe
// points it at a candidate heimdall build instead of the go test binary.
func TestEmployeeHookBinary(t *testing.T) {
	self, _ := os.Executable()
	hook := func() string {
		args, err := employeeArgs("claude", Launch{Home: "/home/e"}, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(args, " ")
	}
	if !strings.Contains(hook(), "'"+self+"' hook employee-guard") {
		t.Fatal("default hook is not this executable")
	}
	old := employeeHookBinary
	employeeHookBinary = func() (string, error) { return "/var/tmp/probe 1/heimdall", nil }
	t.Cleanup(func() { employeeHookBinary = old })
	if got := hook(); !strings.Contains(got, `'/var/tmp/probe 1/heimdall' hook employee-guard`) || strings.Contains(got, self) {
		t.Fatal("override not used:", got)
	}
}

func TestCheckHookBinary(t *testing.T) {
	cred := &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid()), NoSetGroups: true}
	dir := t.TempDir()
	good := filepath.Join(dir, "good")
	// Allows only reads under SharedRoot, like `heimdall hook employee-guard`.
	os.WriteFile(good, []byte("#!/bin/sh\nif grep -q '\"/opt/assistant/'; then d=allow; else d=deny; fi\necho \"{\\\"hookSpecificOutput\\\":{\\\"permissionDecision\\\":\\\"$d\\\"}}\"\n"), 0755)
	if err := checkHookBinary(good, cred); err != nil {
		t.Fatal(err)
	}
	permissive := filepath.Join(dir, "permissive")
	os.WriteFile(permissive, []byte("#!/bin/sh\ncat >/dev/null\necho '{\"hookSpecificOutput\":{\"permissionDecision\":\"allow\"}}'\n"), 0755)
	for _, bin := range []string{"", "relative/heimdall", filepath.Join(dir, "missing"), permissive} {
		if checkHookBinary(bin, cred) == nil {
			t.Errorf("%q accepted", bin)
		}
	}
}
