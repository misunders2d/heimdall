package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/misunders2d/heimdall/internal/harness"
)

// A configured policy_file must be a readable, non-empty UTF-8 regular file
// of at most harness.MaxPolicy bytes; check-config and startup fail closed.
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
		"relative": {"APPEND_SYSTEM.md", false},
	}
	for name, c := range cases {
		raw := `{"data_dir":"/tmp/unused","mode":"corporate","standalone_access":true,"owners":["telegram:1"],"policy_file":"` + c.path + `","run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}}`
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := CheckFile(path); (err == nil) != c.ok {
			t.Errorf("%s: check-config err=%v", name, err)
		}
		cfg, err := Load(path)
		if (err == nil) != c.ok {
			t.Errorf("%s: startup err=%v", name, err)
		}
		if err == nil && cfg.PolicyFile != c.path {
			t.Errorf("%s: policy_file %q", name, cfg.PolicyFile)
		}
	}
}
