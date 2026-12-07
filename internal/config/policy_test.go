package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/harness"
)

// A configured policy_file must be a readable, non-empty UTF-8 regular file
// of at most harness.MaxPolicy bytes; check-config fails closed (run and
// local fail closed when they load it). Load does not read it, so drain and
// sched still reach the database while the policy file is broken.
func TestPolicyFileFailsClosed(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := write("good.md", "policy")
	link := filepath.Join(dir, "link.md")
	if err := os.Symlink("good.md", link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo.md")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		path string
		ok   bool
	}{
		"good":     {good, true},
		"symlink":  {link, true},
		"at cap":   {write("cap.md", strings.Repeat("a", harness.MaxPolicy)), true},
		"missing":  {filepath.Join(dir, "missing.md"), false},
		"oversize": {write("big.md", strings.Repeat("a", harness.MaxPolicy+1)), false},
		"empty":    {write("empty.md", ""), false},
		"non-utf8": {write("bin.md", "\xff\xfe policy"), false},
		"dir":      {dir, false},
		"fifo":     {fifo, false},
		"relative": {"APPEND_SYSTEM.md", false},
	}
	for name, c := range cases {
		raw := `{"data_dir":"/tmp/unused","mode":"corporate","standalone_access":true,"owners":["telegram:1"],"policy_file":"` + c.path + `","run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}}`
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := CheckFile(path)
			done <- err
		}()
		select {
		case err := <-done:
			if (err == nil) != c.ok {
				t.Errorf("%s: check-config err=%v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: check-config blocked", name)
		}
		cfg, err := Load(path)
		want := c.path
		if name == "relative" { // made absolute against the working directory
			want, _ = filepath.Abs(c.path)
		}
		if err != nil {
			t.Errorf("%s: Load (drain, sched) failed on the policy file: %v", name, err)
		} else if cfg.PolicyFile != want {
			t.Errorf("%s: policy_file %q", name, cfg.PolicyFile)
		}
	}
}
