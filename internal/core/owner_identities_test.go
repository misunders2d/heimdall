package core

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func ownerFiles(t *testing.T, identities string) string {
	t.Helper()
	dir := t.TempDir()
	for name, v := range map[string]string{"whitelist.json": `{}`, "blacklist.json": `{}`, "admins.json": `{}`, "capabilities.json": `{}`, "identities.json": identities} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func slackBound(email, member string) Principal {
	p := SlackPrincipal(email, "T", "")
	p.SlackUserID = member
	return p
}

func checkIdentities(t *testing.T, a Access, bound []Principal, cases map[string][]string) {
	t.Helper()
	for key, want := range cases {
		got, err := a.OwnerIdentities(key, bound)
		var keys []string
		for _, p := range got {
			keys = append(keys, p.Key())
		}
		if err != nil || !slices.Equal(keys, want) {
			t.Errorf("%q: %q %v, want %q", key, keys, err, want)
		}
	}
}

// The owner identities a private copy may go to: the same person's only,
// its own first, owners only, only those with a verified private chat, and
// an error rather than a guess when the files are missing.
func TestOwnerIdentities(t *testing.T) {
	t.Setenv("ADMIN_USER_IDS", "tg_user_1,owner@example.test,second@example.test,third@example.test")
	dir := ownerFiles(t, `{"principals":{"owner@example.test":{"aliases":["tg_user_1"]}}}`)
	a := Access{Dir: dir}
	bound := []Principal{slackBound("emp@example.test", "UEMP"), {Platform: PlatformTelegram, ID: "1"}, slackBound("owner@example.test", "UOWNER"), slackBound("second@example.test", "USECOND")}
	checkIdentities(t, a, bound, map[string][]string{
		"slack:owner@example.test":  {"slack:owner@example.test", "telegram:1"},
		"telegram:1":                {"telegram:1", "slack:owner@example.test"},
		"slack:second@example.test": {"slack:second@example.test"},
		"slack:third@example.test":  nil, // never wrote privately
		"slack:emp@example.test":    nil,
		"local:1":                   nil, // another platform's "1"
		"":                          nil,
	})
	if err := os.Remove(filepath.Join(dir, "identities.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.OwnerIdentities("telegram:1", bound); !errors.Is(err, ErrAccessUnavailable) {
		t.Fatalf("unreadable access files: %v", err)
	}
}

// An owner listed only by their Slack member ID, with no email alias, is
// found through the member ID their private chat was verified with.
func TestOwnerIdentitiesByMemberID(t *testing.T) {
	slack, tg := slackBound("owner@example.test", "U123"), Principal{Platform: PlatformTelegram, ID: "1"}
	other := slackBound("other@example.test", "U999")
	for _, admin := range []string{"U123", "sl_user_U123"} {
		t.Setenv("ADMIN_USER_IDS", admin)
		a := Access{Dir: ownerFiles(t, `{"principals":{"owner":{"aliases":["sl_user_U123","tg_user_1"]}}}`)}
		checkIdentities(t, a, []Principal{other, tg, slack}, map[string][]string{
			slack.Key(): {slack.Key(), tg.Key()},
			tg.Key():    {tg.Key(), slack.Key()},
			other.Key(): nil,
		})
		a.Dir = ownerFiles(t, `{}`)
		checkIdentities(t, a, []Principal{other, tg, slack}, map[string][]string{slack.Key(): {slack.Key()}, tg.Key(): nil})
		// The same email on another account is not that owner.
		checkIdentities(t, a, []Principal{slackBound("owner@example.test", "U777")}, map[string][]string{slack.Key(): nil})
	}
}
