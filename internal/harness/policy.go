package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"github.com/misunders2d/heimdall/internal/core"
)

// MaxPolicy caps the owner's policy file (APPEND_SYSTEM.md), in bytes. The
// policy is separate from a conversation's Instructions (their own cap is
// pinned in the router's cache guard) and goes ahead of them, so every
// conversation shares it as one cached prefix.
const MaxPolicy = 3500

// maxSharedAgents caps the shared AGENTS.md an employee Claude launch carries
// in its system prompt (the owner's hard AGENTS.md size rule).
const maxSharedAgents = 20000

// sharedAgentsPath is the canonical AGENTS.md employee Claude reads; only
// tests change it (SetSharedAgentsPath).
var sharedAgentsPath = SharedRoot + "/AGENTS.md"

// SetSharedAgentsPath points employee Claude at another AGENTS.md and returns
// the restore function. Tests only (fake engines need no /opt/assistant);
// production never calls it.
func SetSharedAgentsPath(p string) func() {
	old := sharedAgentsPath
	sharedAgentsPath = p
	return func() { sharedAgentsPath = old }
}

// PolicySnapshot is the policy one launch carries: the canonical text
// (trimmed file contents, exactly the bytes injected) and its SHA-256.
type PolicySnapshot struct {
	Text string
	Hash string
}

// ReadPolicy reads and validates a policy file: a readable regular file
// (symlinks followed), valid UTF-8, not blank, at most MaxPolicy bytes.
func ReadPolicy(path string) (PolicySnapshot, error) {
	s, _, err := readPolicy(path)
	return s, err
}

type policyKey struct {
	dev, ino    uint64
	mtime, size int64
}

func readPolicy(path string) (PolicySnapshot, policyKey, error) {
	text, key, err := readBounded(path, MaxPolicy)
	if err != nil {
		return PolicySnapshot{}, key, fmt.Errorf("policy_file: %w", err)
	}
	sum := sha256.Sum256([]byte(text))
	return PolicySnapshot{Text: text, Hash: hex.EncodeToString(sum[:])}, key, nil
}

// readBounded reads a small UTF-8 text file, following symlinks, and returns
// its trimmed text and its identity (device, inode, mtime, size). It opens
// non-blocking so a FIFO fails the regular-file check instead of hanging.
func readBounded(path string, max int64) (string, policyKey, error) {
	var key policyKey
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", key, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", key, err
	}
	if !st.Mode().IsRegular() {
		return "", key, fmt.Errorf("%s is not a regular file", path)
	}
	key.size, key.mtime = st.Size(), st.ModTime().UnixNano()
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		key.dev, key.ino = uint64(sys.Dev), uint64(sys.Ino)
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return "", key, err
	}
	switch {
	case int64(len(data)) > max:
		return "", key, fmt.Errorf("%s is over %d bytes", path, max)
	case !utf8.Valid(data):
		return "", key, fmt.Errorf("%s is not valid UTF-8", path)
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return "", key, fmt.Errorf("%s is empty", path)
	}
	return text, key, nil
}

// Policy serves the owner's policy file to every launch. It re-reads the
// file only when its identity changed (device, inode, mtime, size) and keeps
// the last good copy when a later read fails, logging that failure once.
type Policy struct {
	path    string
	log     func(string)
	mu      sync.Mutex
	key     policyKey
	good    PolicySnapshot
	lastErr string
}

// NewPolicy loads path; the first read must succeed (fail closed at startup).
func NewPolicy(path string, log func(string)) (*Policy, error) {
	s, key, err := readPolicy(path)
	if err != nil {
		return nil, err
	}
	return &Policy{path: path, log: log, key: key, good: s}, nil
}

// Current is the policy for a launch now. A nil Policy is none.
func (p *Policy) Current() PolicySnapshot {
	if p == nil {
		return PolicySnapshot{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, err := os.Stat(p.path); err == nil {
		key := policyKey{size: st.Size(), mtime: st.ModTime().UnixNano()}
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			key.dev, key.ino = uint64(sys.Dev), uint64(sys.Ino)
		}
		if key == p.key {
			return p.good
		}
	}
	s, key, err := readPolicy(p.path)
	if err != nil {
		if msg := err.Error(); msg != p.lastErr {
			p.lastErr = msg
			if p.log != nil {
				p.log("policy file unreadable, keeping the last good copy: " + msg)
			}
		}
		return p.good
	}
	p.key, p.good, p.lastErr = key, s, ""
	return s
}

// employeeAgents is the shared AGENTS.md employee Claude and AGY carry in
// their system prompt (neither reads a native instructions file).
func employeeAgents() (string, error) {
	text, _, err := readBounded(sharedAgentsPath, maxSharedAgents)
	if err != nil {
		return "", errors.New("employee: shared AGENTS.md unavailable: " + err.Error())
	}
	return text, nil
}

// sessionRules is the one native session-rules string a launch carries: the
// owner's policy first (a prefix every conversation shares), then the
// conversation's Instructions. Employee Claude and AGY also carry the
// shared AGENTS.md ahead of both. Owner AGY takes no policy (its GEMINI.md
// includes the owner's files); its Instructions go in ACP
// systemPrompt.append, as employee AGY's whole rules do.
func (s Spec) sessionRules() string {
	var parts []string
	if s.Harness != "agy" || s.Caller.Role == core.RoleEmployee {
		parts = append(parts, s.agents, s.Policy.Text)
	}
	parts = append(parts, s.Instructions)
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n\n")
}

// policyLaunch adds what a launch carrying the owner's policy needs besides
// the rules text. Claude (Plan A, proven on 2.1.337): a stable system prompt,
// so a relaunch with --resume reads the whole cached prefix and still sees an
// updated --append-system-prompt. Owner launches also get the markers that
// tell the owner's own prompt hook the policy is already in the system
// prompt, so it never adds a second copy (Claude, per session). Codex needs
// nothing: its developerInstructions replace config.toml's
// developer_instructions, and it runs no policy prompt hook.
func policyLaunch(s Spec, args, env []string) ([]string, []string, error) {
	switch s.Harness {
	case "claude":
		args = append(args, "--system-prompt-snapshot", "off", "--exclude-dynamic-system-prompt-sections")
		if s.Caller.Role == core.RoleOwner {
			if s.Session.ID == "" {
				return nil, nil, errors.New("claude session needs an ID")
			}
			env = setEnv(env, "HEIMDALL_POLICY_SESSION", s.Session.ID)
		}
	}
	return args, env, nil
}
