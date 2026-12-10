package core

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The owner identities a private copy may go to: the same person's only,
// owners only, and an error rather than a guess when the files are missing.
func TestOwnerIdentities(t *testing.T) {
	t.Setenv("ADMIN_USER_IDS", "tg_user_1,owner@example.test,second@example.test")
	dir := t.TempDir()
	for name, v := range map[string]string{"whitelist.json": `{}`, "blacklist.json": `{}`, "admins.json": `{}`, "capabilities.json": `{}`,
		"identities.json": `{"principals":{"owner@example.test":{"aliases":["tg_user_1"]}}}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a := Access{Dir: dir}
	for key, want := range map[string][]string{
		"slack:owner@example.test":  {"slack:owner@example.test", "telegram:1"},
		"telegram:1":                {"slack:owner@example.test", "telegram:1"},
		"slack:second@example.test": {"slack:second@example.test"},
		"slack:emp@example.test":    nil,
		"":                          nil,
	} {
		got, err := a.OwnerIdentities(key)
		slices.Sort(got)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %q %v, want %q", key, got, err, want)
		}
	}
	if err := os.Remove(filepath.Join(dir, "identities.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.OwnerIdentities("telegram:1"); !errors.Is(err, ErrAccessUnavailable) {
		t.Fatalf("unreadable access files: %v", err)
	}
}
