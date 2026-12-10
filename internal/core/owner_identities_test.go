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

func checkIdentities(t *testing.T, a Access, bound []Principal, cases map[Principal][]string) {
	t.Helper()
	for who, want := range cases {
		got, err := a.OwnerIdentities(who, bound)
		var names []string
		for _, p := range got {
			name := p.Key()
			if p.SlackUserID != "" {
				name += "/" + p.SlackUserID
			}
			names = append(names, name)
		}
		if err != nil || !slices.Equal(names, want) {
			t.Errorf("%s/%s: %q %v, want %q", who.Key(), who.SlackUserID, names, err, want)
		}
	}
}

var boundTG = Principal{Platform: PlatformTelegram, ID: "1"}

// The owner identities a private copy may go to: the same person's only,
// its own first, owners only, only those with a verified private chat, and
// an error rather than a guess when the files are missing.
func TestOwnerIdentities(t *testing.T) {
	t.Setenv("ADMIN_USER_IDS", "tg_user_1,owner@example.test,second@example.test,third@example.test")
	dir := ownerFiles(t, `{"principals":{"owner@example.test":{"aliases":["tg_user_1"]}}}`)
	a := Access{Dir: dir}
	boss, emp, second := slackBound("owner@example.test", "UOWNER"), slackBound("emp@example.test", "UEMP"), slackBound("second@example.test", "USECOND")
	bound := []Principal{emp, boundTG, boss, second}
	checkIdentities(t, a, bound, map[Principal][]string{
		boss:    {"slack:owner@example.test/UOWNER", "telegram:1"},
		boundTG: {"telegram:1", "slack:owner@example.test/UOWNER"},
		second:  {"slack:second@example.test/USECOND"},
		slackBound("third@example.test", "UTHIRD"): nil, // never wrote privately
		emp:                          nil,
		slackBound(boss.ID, ""):      nil, // which account is unknown
		{Platform: "local", ID: "1"}: nil, // another platform's "1"
		{}:                           nil,
	})
	if err := os.Remove(filepath.Join(dir, "identities.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.OwnerIdentities(boundTG, bound); !errors.Is(err, ErrAccessUnavailable) {
		t.Fatalf("unreadable access files: %v", err)
	}
}

// An owner listed only by their Slack member ID, with no email alias, is
// found through the member ID their private chat was verified with.
func TestOwnerIdentitiesByMemberID(t *testing.T) {
	slack, other := slackBound("owner@example.test", "U123"), slackBound("other@example.test", "U999")
	for _, admin := range []string{"U123", "sl_user_U123"} {
		t.Setenv("ADMIN_USER_IDS", admin)
		a := Access{Dir: ownerFiles(t, `{"principals":{"owner":{"aliases":["sl_user_U123","tg_user_1"]}}}`)}
		checkIdentities(t, a, []Principal{other, boundTG, slack}, map[Principal][]string{
			slack:   {"slack:owner@example.test/U123", "telegram:1"},
			boundTG: {"telegram:1", "slack:owner@example.test/U123"},
			other:   nil,
		})
		a.Dir = ownerFiles(t, `{}`)
		checkIdentities(t, a, []Principal{other, boundTG, slack}, map[Principal][]string{slack: {"slack:owner@example.test/U123"}, boundTG: nil})
		// The same email on another account is not that owner.
		moved := slackBound("owner@example.test", "U777")
		checkIdentities(t, a, []Principal{moved}, map[Principal][]string{slack: nil, moved: nil})
	}
}

// Another member who inherits an owner's email, an owner too, is not that
// person: neither reaches the other's private chats, however the access
// files link the former owner's Telegram.
func TestOwnerIdentitiesOfAnInheritedEmail(t *testing.T) {
	t.Setenv("ADMIN_USER_IDS", "tg_user_1,owner@example.test")
	old, heir := slackBound("owner@example.test", "UOLD"), slackBound("owner@example.test", "UNEW")
	for _, tc := range []struct{ identities, oldTG string }{
		{`{"principals":{"former":{"aliases":["sl_user_UOLD","tg_user_1"]}}}`, "telegram:1"}, // by member ID
		{`{"principals":{"owner@example.test":{"aliases":["tg_user_1"]}}}`, ""},              // by the email alone: nobody's now
		{`{"principals":{"owner@example.test":{"aliases":["sl_user_UOLD","tg_user_1"]}}}`, "telegram:1"},
	} {
		a := Access{Dir: ownerFiles(t, tc.identities)}
		oldChats, tgChats := []string{"slack:owner@example.test/UOLD"}, []string{"telegram:1"}
		if tc.oldTG != "" {
			oldChats, tgChats = append(oldChats, tc.oldTG), append(tgChats, oldChats[0])
		}
		checkIdentities(t, a, []Principal{old, boundTG}, map[Principal][]string{heir: nil})
		checkIdentities(t, a, []Principal{heir, old, boundTG}, map[Principal][]string{
			heir:    {"slack:owner@example.test/UNEW"},
			old:     oldChats,
			boundTG: tgChats,
		})
		// The same member ID in another workspace is another account.
		elsewhere := old
		elsewhere.Team = "T2"
		checkIdentities(t, Access{Owners: map[string]bool{old.Key(): true}}, []Principal{elsewhere}, map[Principal][]string{old: nil})
	}
}
