//go:build linux

package harness

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// AgySandbox is `heimdall hook agy-sandbox -- <agy> <args...>`, which every
// employee AGY launch runs through (Start): it confines this process with a
// Linux Landlock ruleset, then execs agy in it, so agy, its tools and
// every child it starts (the PreToolUse guard included) are confined by
// the kernel, whatever agy's own --sandbox, permissions or hooks do. It
// reads only what Heimdall set (HEIMDALL_AGY_LEASE, HEIMDALL_TURN_DIR) and
// fixed paths, never model input. Landlock missing, or any rule that
// cannot be made, refuses the launch: agy never runs unconfined.
//
// Read and execute: the system's programs and libraries, the shared root,
// this binary and agy. Read: the name service, TLS and time zone files,
// the process's own /proc entry (/proc/self, never /proc: exec keeps the
// pid, so no other process's environment is readable), CPU and memory
// facts, random devices, the turn directory and the lease's config/. Read
// and write: the lease's antigravity-cli (agy's app data) and tmp, and
// /dev/null. Nothing else: no other lease, no home, no /root.
func AgySandbox(argv []string) error {
	if len(argv) == 0 || !cleanAbsDir(argv[0]) {
		return errors.New("agy-sandbox: an absolute agy path is required")
	}
	lease, turn := os.Getenv("HEIMDALL_AGY_LEASE"), os.Getenv("HEIMDALL_TURN_DIR")
	if !cleanAbsDir(lease) || !cleanAbsDir(turn) {
		return errors.New("agy-sandbox: HEIMDALL_AGY_LEASE and HEIMDALL_TURN_DIR must be clean absolute paths")
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("agy-sandbox: %v", err)
	}
	// Verify the lease directory itself is not a symlink (and sits on a
	// real directory path) before building rules beneath it.
	if fd, err := unix.Open(lease, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0); err != nil {
		return fmt.Errorf("agy-sandbox: lease %s: %v", lease, err)
	} else {
		var st unix.Stat_t
		err = unix.Fstat(fd, &st)
		unix.Close(fd)
		if err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return fmt.Errorf("agy-sandbox: lease %s is not a directory", lease)
		}
	}
	abi, err := landlockABI()
	if err != nil {
		return fmt.Errorf("agy-sandbox: Landlock unavailable (%v); refusing to run agy unconfined", err)
	}
	// Landlock and no_new_privs bind the calling thread, which then execs:
	// it is never released to other goroutines.
	runtime.LockOSThread()
	if err = landlockRestrict(abi, agySandboxRules(lease, turn, self, argv[0])); err != nil {
		return fmt.Errorf("agy-sandbox: %v; refusing to run agy unconfined", err)
	}
	return syscall.Exec(argv[0], argv, os.Environ())
}

// cleanAbsDir: absolute, clean, and not / itself.
func cleanAbsDir(p string) bool {
	return p != "" && p != "/" && filepath.IsAbs(p) && filepath.Clean(p) == p
}

// sandboxRule grants access beneath path. Optional rules on a path that
// does not exist are skipped (that only grants less); required ones fail.
type sandboxRule struct {
	path     string
	access   uint64
	required bool
	noFollow bool
}

const (
	llRead  = unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR
	llExec  = llRead | unix.LANDLOCK_ACCESS_FS_EXECUTE
	llWrite = llRead | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_MAKE_REG | unix.LANDLOCK_ACCESS_FS_MAKE_SYM |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
		unix.LANDLOCK_ACCESS_FS_REFER | unix.LANDLOCK_ACCESS_FS_TRUNCATE
	// llFile are the rights Landlock accepts on a file that is not a directory.
	llFile = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE
	// llABI1 is every filesystem right of Landlock ABI 1.
	llABI1 = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM
)

// agySandboxRules is the employee AGY allowlist (see AgySandbox).
func agySandboxRules(lease, turn, self, agy string) []sandboxRule {
	var rules []sandboxRule
	for _, p := range []string{"/usr", "/lib", "/lib64", "/bin", "/sbin", SharedRoot} {
		rules = append(rules, sandboxRule{path: p, access: llExec})
	}
	for _, p := range []string{self, agy} {
		rules = append(rules, sandboxRule{path: p, access: llExec, required: true})
		if real, err := filepath.EvalSymlinks(p); err == nil && real != p {
			rules = append(rules, sandboxRule{path: real, access: llExec, required: true})
		}
	}
	for _, p := range []string{"/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/ssl", "/etc/ca-certificates", "/etc/pki",
		"/etc/localtime", "/etc/passwd", "/etc/group", "/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d",
		"/etc/protocols", "/etc/services", "/etc/gai.conf", "/proc/self", "/proc/cpuinfo", "/proc/meminfo", "/proc/stat",
		"/proc/sys", "/sys/fs/cgroup", "/sys/devices/system/cpu", "/dev/urandom", "/dev/random", "/dev/zero"} {
		rules = append(rules, sandboxRule{path: p, access: llRead})
	}
	rules = append(rules,
		sandboxRule{path: turn, access: llRead, required: true, noFollow: true},
		sandboxRule{path: filepath.Join(lease, "config"), access: llRead, required: true, noFollow: true},
		sandboxRule{path: filepath.Join(lease, agyAppDir), access: llWrite, required: true, noFollow: true},
		sandboxRule{path: filepath.Join(lease, "tmp"), access: llWrite, required: true, noFollow: true},
		sandboxRule{path: "/dev/null", access: llWrite, required: true},
	)
	return rules
}

// landlockMinABI is the minimum Landlock ABI required: ABI 3 adds
// LANDLOCK_ACCESS_FS_TRUNCATE so read-only grants also block truncation.
const landlockMinABI = 3

// landlockABI is the kernel's Landlock ABI version (must be >= 3).
func landlockABI() (int, error) {
	v, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if e != 0 {
		return 0, e
	}
	if int(v) < landlockMinABI {
		return 0, fmt.Errorf("Landlock ABI %d (< %d: truncate confinement required)", int(v), landlockMinABI)
	}
	return int(v), nil
}

// landlockHandled is every filesystem right the ABI knows: each is denied
// unless a rule grants it.
func landlockHandled(abi int) uint64 {
	h := uint64(llABI1)
	if abi >= 2 {
		h |= unix.LANDLOCK_ACCESS_FS_REFER
	}
	if abi >= 3 {
		h |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	return h
}

// landlockRestrict applies rules to the calling thread (and what it execs).
func landlockRestrict(abi int, rules []sandboxRule) error {
	handled := landlockHandled(abi)
	attr := unix.LandlockRulesetAttr{Access_fs: handled}
	// Only the filesystem field: every Landlock ABI accepts that size, and
	// the network stays as it is.
	fd, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Offsetof(attr.Access_net), 0)
	if e != 0 {
		return fmt.Errorf("landlock_create_ruleset: %v", e)
	}
	ruleset := int(fd)
	defer unix.Close(ruleset)
	for _, r := range rules {
		if err := landlockAdd(ruleset, handled, r); err != nil {
			return err
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %v", err)
	}
	if _, _, e := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(ruleset), 0, 0); e != 0 {
		return fmt.Errorf("landlock_restrict_self: %v", e)
	}
	return nil
}

func landlockAdd(ruleset int, handled uint64, r sandboxRule) error {
	flags := unix.O_PATH | unix.O_CLOEXEC
	if r.noFollow {
		flags |= unix.O_NOFOLLOW
	}
	fd, err := unix.Open(r.path, flags, 0)
	if err != nil {
		if !r.required && errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("sandbox path %s: %v", r.path, err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("sandbox path %s: %v", r.path, err)
	}
	access := r.access & handled
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		access &= llFile
	}
	if access == 0 {
		return nil
	}
	attr := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(fd)}
	if _, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&attr)), 0, 0, 0); e != 0 {
		return fmt.Errorf("landlock_add_rule %s: %v", r.path, e)
	}
	return nil
}
