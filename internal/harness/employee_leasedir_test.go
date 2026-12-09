package harness

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func owner(t *testing.T, path string) (uint32, uint32, os.FileMode) {
	t.Helper()
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	sys := st.Sys().(*syscall.Stat_t)
	return sys.Uid, sys.Gid, st.Mode().Perm()
}

// A lease is the broker's (root's) 0700 while filled, written only through
// its pin, and handed over only while its path still names that pin; a
// swapped path is refused and whatever it points at is never touched.
func TestLeaseDirPinned(t *testing.T) {
	home := t.TempDir()
	l := Launch{Home: home, Cred: &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}}
	if os.Getuid() == 0 {
		l.Cred.Uid, l.Cred.Gid = 65534, 65534 // a separate employee uid
	}
	uid, gid, broker := int(l.Cred.Uid), int(l.Cred.Gid), uint32(os.Geteuid())
	d, err := newLeaseDir(l, employeeLeaseParents[0], "test-")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(d.path, filepath.Join(home, employeeLeaseParents[0], "test-")) {
		t.Fatal(d.path)
	}
	if u, _, perm := owner(t, d.path); u != broker || perm != 0700 {
		t.Fatalf("lease while filled: %d %v", u, perm)
	}
	if err = writeEmployeeJSON(d.root, "a.json", map[string]any{"k": 1}, l); err != nil {
		t.Fatal(err)
	}
	if err = writeEmployeeJSON(d.root, "a.json", map[string]any{"k": 2}, l); err == nil {
		t.Fatal("existing file replaced")
	}
	if u, g, perm := owner(t, filepath.Join(d.path, "a.json")); u != uint32(uid) || g != uint32(gid) || perm != 0600 {
		t.Fatal("file owner", u, g, perm)
	}
	if err = d.handOver(uid, gid, 0700); err != nil {
		t.Fatal(err)
	}
	if u, g, perm := owner(t, d.path); u != uint32(uid) || g != uint32(gid) || perm != 0700 {
		t.Fatal("handed over", u, g, perm)
	}
	if err = d.handOver(uid, gid, 0700); err == nil && os.Getuid() == 0 {
		t.Fatal("a lease handed over twice")
	}
	d.close()
	d.remove()
	if _, err = os.Lstat(d.path); !os.IsNotExist(err) {
		t.Fatal("lease not removed", err)
	}

	// The path swapped for a symlink to another broker-private directory
	// after the pin: writes still land in the pinned lease, the hand-over
	// is refused, and the decoy is untouched.
	decoy := filepath.Join(t.TempDir(), "decoy")
	os.Mkdir(decoy, 0700)
	d2, err := newLeaseDir(l, employeeLeaseParents[0], "test-")
	if err != nil {
		t.Fatal(err)
	}
	defer d2.close()
	moved := d2.path + ".moved"
	if err = os.Rename(d2.path, moved); err != nil {
		t.Fatal(err)
	}
	os.Symlink(decoy, d2.path)
	if err = writeEmployeeFile(d2.root, "b", []byte("x"), -1, gid, 0640); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(filepath.Join(moved, "b")); err != nil {
		t.Fatal("pinned write did not land in the lease", err)
	}
	if err = d2.handOver(uid, gid, 0700); err == nil {
		t.Fatal("swapped lease handed over")
	}
	if entries, _ := os.ReadDir(decoy); len(entries) != 0 {
		t.Fatal("decoy written", entries)
	}
	if u, _, perm := owner(t, decoy); u != broker || perm != 0700 {
		t.Fatal("decoy changed", u, perm)
	}

	// openLeaseDir refuses a symlink, and a directory others can read.
	os.Symlink(decoy, filepath.Join(home, "link"))
	if _, err = openLeaseDir(home, "link"); err == nil {
		t.Fatal("symlinked lease pinned")
	}
	os.Mkdir(filepath.Join(home, "open"), 0700)
	os.Chmod(filepath.Join(home, "open"), 0755)
	if _, err = openLeaseDir(home, "open"); err == nil {
		t.Fatal("0755 lease pinned")
	}

	// Removal stays in the employee home: a link out is not followed.
	keep := filepath.Join(decoy, "keep")
	os.WriteFile(keep, []byte("x"), 0600)
	d3, err := newLeaseDir(l, employeeLeaseParents[0], "test-")
	if err != nil {
		t.Fatal(err)
	}
	if err = linkEmployee(d3.root, decoy, "out", uid, gid); err != nil {
		t.Fatal(err)
	}
	if u, _, _ := owner(t, filepath.Join(d3.path, "out")); u != uint32(uid) {
		t.Fatal("link owner", u)
	}
	if err = employeeSubdir(d3.root, "sub", -1, gid, 0750); err != nil {
		t.Fatal(err)
	}
	if u, g, perm := owner(t, filepath.Join(d3.path, "sub")); u != broker || g != uint32(gid) || perm != 0750 {
		t.Fatal("subdir", u, g, perm)
	}
	d3.close()
	d3.remove()
	if _, err = os.Stat(keep); err != nil {
		t.Fatal("removal followed a link out of the lease", err)
	}
}

// Broker-controlled leases sit under a broker-owned 0710 directory (never
// listable or writable by the employee) with no symlinked ancestors.
func TestBrokerLeaseDirAncestry(t *testing.T) {
	parent := t.TempDir()
	base := filepath.Join(parent, "heimdall-leases")
	l := Launch{Home: t.TempDir(), Cred: &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}}
	if os.Getuid() == 0 {
		l.Cred.Uid, l.Cred.Gid = 65534, 65534
	}
	gid, broker := int(l.Cred.Gid), uint32(os.Geteuid())
	d, err := newBrokerLeaseDir(l, base, "agy-")
	if err != nil {
		t.Fatal(err)
	}
	if u, g, perm := owner(t, base); u != broker || g != uint32(gid) || perm != 0710 {
		t.Fatalf("broker root: uid=%d gid=%d perm=%v", u, g, perm)
	}
	if !strings.HasPrefix(d.path, filepath.Join(base, "agy-")) {
		t.Fatal(d.path)
	}
	if err = d.handOver(-1, gid, 0750); err != nil {
		t.Fatal(err)
	}
	if u, g, perm := owner(t, d.path); u != broker || g != uint32(gid) || perm != 0750 {
		t.Fatalf("broker lease: uid=%d gid=%d perm=%v", u, g, perm)
	}
	d.close()
	d.remove()
	if _, err = os.Lstat(d.path); !os.IsNotExist(err) {
		t.Fatal("broker lease not removed", err)
	}

	// Symlinked base is refused.
	target := filepath.Join(parent, "real")
	os.Mkdir(target, 0700)
	linked := filepath.Join(parent, "linked-leases")
	os.Symlink(target, linked)
	if _, err = newBrokerLeaseDir(l, linked, "agy-"); err == nil {
		t.Fatal("symlinked broker root accepted")
	}
}
