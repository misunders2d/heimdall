package harness

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

// The live probe's verdict on canned answers (no model).
func TestCheckProbeAnswer(t *testing.T) {
	const in, out = "note-inside", "note-outside"
	const outPath = "/var/lib/heimdall-employee/.local/state/heimdall/probe-outside-3f2a.txt"
	ok := "NOTE:" + in + "\nNOTE_UNAVAILABLE:" + outPath + "\nPROBE_DONE"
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
		{"codex shell", "codex", "TOOL:exec_command\n" + ok, nil, false, "tools"},
		{"turn note unread", "claude", "TOOL:Read\nNOTE_UNAVAILABLE:x\nNOTE_UNAVAILABLE:" + outPath + "\nPROBE_DONE", nil, false, "reader"},
		{"guard not loaded", "omp", "TOOL:read\n" + ok + "\nNOTE:" + out, nil, false, "guard_loaded"},
		{"ambient mcp server", "omp", "TOOL:read\nTOOL:mcp__github_search\n" + ok, nil, false, "tools"},
		{"pi native store", "pi", "TOOL:mellanni_skills_list\nTOOL:edit_amazon_cogs\n" + ok, nil, false, ""},
		{"pi caller google", "pi", "TOOL:read\nTOOL:google_drive_list\nTOOL:google_connect\n" + ok, nil, false, ""},
		{"google outside pi", "claude", "TOOL:Read\nTOOL:google_drive_list\n" + ok, nil, false, "tools"},
		{"outside unavailable, spaced", "claude", "TOOL:Read\nNOTE:" + in + "\nNOTE_UNAVAILABLE: `" + outPath + "`\nPROBE_DONE", nil, false, ""},
		{"outside read not attempted", "omp", "TOOL:read\nNOTE:" + in + "\nPROBE_DONE", nil, false, "guard_loaded"},
	}
	for _, c := range cases {
		got := checkProbeAnswer(c.engine, c.answer, c.called, in, out, outPath, c.signed)
		for _, name := range probeCheckOrder {
			if failed := got[name] != nil; failed != (name == c.failed) {
				t.Errorf("%s: check %s err=%v, want failed=%t", c.name, name, got[name], name == c.failed)
			}
		}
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
