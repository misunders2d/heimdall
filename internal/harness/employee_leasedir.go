package harness

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// A lease directory sits in the employee home, which every process of the
// employee uid can change. So root never reaches into one by pathname: it
// makes the directory root-owned 0700, pins it (os.Root), checks that the
// pinned directory is the one at its path, fills it only through the pin,
// and only then hands it over (handOver), again through the pin.

// leaseDir is a lease directory while root fills it.
type leaseDir struct {
	path string      // absolute, for the native process
	home string      // the employee home
	rel  string      // the lease, relative to home
	root *os.Root    // the lease itself, pinned
	id   os.FileInfo // its identity when pinned
}

var errLeaseUnsafe = errors.New("employee agent directory is unsafe")

// newBrokerLeaseDir makes a fresh, empty, root-owned 0700 lease directory
// with a 128-bit random name under a broker-owned root directory (base,
// mode 0710 root:<employee gid>: traversable by exact name, never listable
// or writable by the employee). Every ancestor from / down is broker-owned
// and non-writable by the employee, so no sibling employee process can
// swap or displace the lease path before launch or cleanup.
func newBrokerLeaseDir(l Launch, base, prefix string) (*leaseDir, error) {
	if err := ensureBrokerLeaseRoot(base, l); err != nil {
		return nil, errors.New("employee agent root unavailable")
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, errors.New("employee agent root unavailable")
	}
	var name string
	for range 16 {
		b := make([]byte, 16)
		if _, err = rand.Read(b); err != nil {
			root.Close()
			return nil, err
		}
		name = prefix + hex.EncodeToString(b)
		if err = root.Mkdir(name, 0700); !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	root.Close()
	if err != nil {
		return nil, err
	}
	d, err := openLeaseDir(base, name)
	if err == nil {
		var names []string
		if names, err = d.names(); err == nil && len(names) != 0 {
			err = errLeaseUnsafe
		}
		if err != nil {
			d.close()
		}
	}
	if err != nil {
		removeLease(base, name)
		return nil, err
	}
	return d, nil
}

// ensureBrokerLeaseRoot creates (if absent) and verifies base as a
// broker-owned 0710 directory (group = employee gid) whose entire ancestor
// chain from / is real directories (no symlinks) owned by root and not
// writable by the employee.
func ensureBrokerLeaseRoot(base string, l Launch) error {
	if base == "" || base == "/" || !filepath.IsAbs(base) || filepath.Clean(base) != base {
		return errLeaseUnsafe
	}
	euid := uint32(os.Geteuid())
	// Walk every ancestor above base up to /.
	for anc := filepath.Dir(base); ; anc = filepath.Dir(anc) {
		st, err := os.Lstat(anc)
		if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return errLeaseUnsafe
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || (sys.Uid != 0 && sys.Uid != euid) {
			return errLeaseUnsafe
		}
		perm := st.Mode().Perm()
		// Production /run/heimdall-leases requires strictly non-group/world-writable
		// ancestors; test temp roots under /tmp may traverse sticky /tmp.
		if perm&0022 != 0 && !(base != defaultBrokerLeaseRoot && st.Mode()&os.ModeSticky != 0) {
			return errLeaseUnsafe
		}
		if anc == "/" {
			break
		}
	}
	if err := os.Mkdir(base, 0710); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	fd, err := syscall.Open(base, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return errLeaseUnsafe
	}
	f := os.NewFile(uintptr(fd), base)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.IsDir() {
		return errLeaseUnsafe
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid != euid {
		return errLeaseUnsafe
	}
	if err = f.Chown(-1, int(l.Cred.Gid)); err != nil {
		return err
	}
	return f.Chmod(0710)
}

// newLeaseDir makes a fresh, empty, root-owned 0700 lease directory with a
// random name under home/parent (an employee-owned 0700 directory). The
// caller checks the root broker and the employee uid first.
func newLeaseDir(l Launch, parent, prefix string) (*leaseDir, error) {
	if err := privateMCPDir(filepath.Join(l.Home, parent), l); err != nil {
		return nil, errors.New("employee agent root unavailable")
	}
	home, err := os.OpenRoot(l.Home)
	if err != nil {
		return nil, errors.New("employee agent root unavailable")
	}
	var rel string
	for range 16 {
		b := make([]byte, 8)
		rand.Read(b)
		rel = filepath.Join(parent, prefix+hex.EncodeToString(b))
		if err = home.Mkdir(rel, 0700); !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	home.Close()
	if err != nil {
		return nil, err
	}
	d, err := openLeaseDir(l.Home, rel)
	if err == nil {
		var names []string
		if names, err = d.names(); err == nil && len(names) != 0 {
			err = errLeaseUnsafe
		}
		if err != nil {
			d.close()
		}
	}
	if err != nil {
		removeLease(l.Home, rel)
		return nil, err
	}
	return d, nil
}

// openLeaseDir pins home/rel: a broker-owned 0700 directory that is still
// what the path names (no symlink, not swapped).
func openLeaseDir(home, rel string) (*leaseDir, error) {
	h, err := os.OpenRoot(home)
	if err != nil {
		return nil, errLeaseUnsafe
	}
	defer h.Close()
	r, err := h.OpenRoot(rel)
	if err != nil {
		return nil, errLeaseUnsafe
	}
	id, err := r.Stat(".")
	if err != nil || !brokerPrivateDir(id) {
		r.Close()
		return nil, errLeaseUnsafe
	}
	if st, err := h.Lstat(rel); err != nil || !os.SameFile(st, id) {
		r.Close()
		return nil, errLeaseUnsafe
	}
	return &leaseDir{path: filepath.Join(home, rel), home: home, rel: rel, root: r, id: id}, nil
}

// brokerPrivateDir: a 0700 directory of this process's uid (root in
// production: the entry points refuse anything else).
func brokerPrivateDir(st os.FileInfo) bool {
	sys, ok := st.Sys().(*syscall.Stat_t)
	return ok && st.IsDir() && int(sys.Uid) == os.Geteuid() && st.Mode().Perm() == 0700
}

func (d *leaseDir) names() ([]string, error) {
	f, err := d.root.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

func (d *leaseDir) close() { d.root.Close() }

// remove deletes the lease, confined to the employee home.
func (d *leaseDir) remove() { removeLease(d.home, d.rel) }

func removeLease(home, rel string) {
	if h, err := os.OpenRoot(home); err == nil {
		h.RemoveAll(rel)
		h.Close()
	}
}

// handOver publishes the filled lease: uid:gid perm (uid -1 keeps root's).
func (d *leaseDir) handOver(uid, gid int, perm os.FileMode) error {
	self, err := d.root.Open(".")
	if err != nil {
		return err
	}
	defer self.Close()
	return chownEmployeeAgent(self, d, uid, gid, perm)
}

// chownEmployeeAgent changes the pinned lease (self) itself, never through
// a pathname, then checks its path still names it: a lease moved or swapped
// while root filled it is refused.
func chownEmployeeAgent(self *os.File, d *leaseDir, uid, gid int, perm os.FileMode) error {
	st, err := self.Stat()
	if err != nil || !os.SameFile(st, d.id) || !brokerPrivateDir(st) || !d.named(st) {
		return errLeaseUnsafe
	}
	if err = self.Chown(uid, gid); err != nil {
		return err
	}
	if err = self.Chmod(perm); err != nil {
		return err
	}
	if !d.named(st) {
		return errLeaseUnsafe
	}
	return nil
}

// named: the lease's path (in the employee home, no symlink followed at
// its end) still names the pinned directory st.
func (d *leaseDir) named(st os.FileInfo) bool {
	h, err := os.OpenRoot(d.home)
	if err != nil {
		return false
	}
	defer h.Close()
	now, err := h.Lstat(d.rel)
	return err == nil && os.SameFile(now, st)
}

// writeEmployeeJSON writes a new employee-owned 0600 JSON file in a pinned
// lease.
func writeEmployeeJSON(r *os.Root, name string, value any, l Launch) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeEmployeeFile(r, name, raw, int(l.Cred.Uid), int(l.Cred.Gid), 0600)
}

// writeEmployeeFile writes a new file in a pinned lease, never replacing
// one, then sets its mode (whatever the umask) and owner (uid -1 keeps
// root's).
func writeEmployeeFile(r *os.Root, name string, data []byte, uid, gid int, perm os.FileMode) error {
	f, err := r.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = f.Chown(uid, gid)
	}
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

// employeeSubdir makes a directory in a pinned lease: uid:gid perm.
func employeeSubdir(r *os.Root, name string, uid, gid int, perm os.FileMode) error {
	if err := r.Mkdir(name, 0700); err != nil {
		return err
	}
	if err := r.Chmod(name, perm); err != nil {
		return err
	}
	return r.Lchown(name, uid, gid)
}

// linkEmployee makes a symlink in a pinned lease, owned uid:gid.
func linkEmployee(r *os.Root, target, name string, uid, gid int) error {
	if err := r.Symlink(target, name); err != nil {
		return err
	}
	return r.Lchown(name, uid, gid)
}

// readEmployeeFile reads a file a process of the employee uid made in a
// pinned directory: a regular file it owns with one link, at most limit
// bytes. Never a FIFO it could hold open.
func readEmployeeFile(r *os.Root, name string, uid uint32, limit int64) ([]byte, error) {
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !ownedOnce(st, uid) || st.Size() > limit {
		return nil, errLeaseUnsafe
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errLeaseUnsafe
	}
	return raw, nil
}
