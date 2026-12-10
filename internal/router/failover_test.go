package router

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/store"
)

// chatIface is a fake platform whose Send fails as the test says.
type chatIface struct {
	*fakeIface
	platform string
	fail     func(core.Outbound) error
	check    func(key, chat string) error // CheckPrivate
}

func (c chatIface) Name() string { return c.platform }

func (c chatIface) CheckPrivate(_ context.Context, key, chat string) error {
	if c.check == nil || c.platform != core.PlatformSlack {
		return nil
	}
	return c.check(key, chat)
}

func (c chatIface) Send(ctx context.Context, out core.Outbound) error {
	if c.fail != nil {
		if err := c.fail(out); err != nil {
			return err
		}
	}
	return c.fakeIface.Send(ctx, out)
}

var errGone = PermanentError{errors.New("slack: channel_not_found")}

// failing makes Send fail for good in chats ("interface/chat").
func failing(chats ...string) func(core.Outbound) error {
	return func(out core.Outbound) error {
		for _, c := range chats {
			if place(out.Conv) == c {
				return errGone
			}
		}
		return nil
	}
}

var (
	bossSlack = core.SlackPrincipal("owner@example.test", "T", "Owner")
	bossTG    = core.Principal{Platform: core.PlatformTelegram, ID: "1", Name: "Owner"}
)

type failoverEnv struct {
	t         *testing.T
	st        *store.Store
	r         *Router
	slack, tg *fakeIface
	access    string // the access files' directory
	db        string
}

// newFailover is delivery alone, on Slack and Telegram, for an owner who
// has written privately on both and is one person by the access files.
func newFailover(t *testing.T, fail func(core.Outbound) error) *failoverEnv {
	return newCheckedFailover(t, fail, nil)
}

func newCheckedFailover(t *testing.T, fail func(core.Outbound) error, check func(key, chat string) error) *failoverEnv {
	t.Helper()
	db := filepath.Join(t.TempDir(), "h.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	e := &failoverEnv{t: t, st: st, db: db, slack: newFakeIface(), tg: newFakeIface(), access: t.TempDir()}
	t.Setenv("ADMIN_USER_IDS", "tg_user_1,owner@example.test")
	for name, v := range map[string]any{"whitelist.json": map[string]any{}, "blacklist.json": map[string]any{}, "admins.json": map[string]any{}, "capabilities.json": map[string]any{},
		"identities.json": map[string]any{"principals": map[string]any{"owner@example.test": map[string]any{"aliases": []string{"tg_user_1"}}}}} {
		b, _ := json.Marshal(v)
		if err := os.WriteFile(filepath.Join(e.access, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i, in := range []core.Inbound{
		{Conv: core.ConvKey{Interface: "slack", Chat: "Downer", Thread: "1.1"}, From: bossSlack, Private: true},
		{Conv: core.ConvKey{Interface: "telegram", Chat: "1"}, From: bossTG, Private: true},
		{Conv: core.ConvKey{Interface: "slack", Chat: "Dcolleague", Thread: "2.2"}, From: bossSlack}, // newer, not private
	} {
		in.MsgID, in.Origin, in.Text = fmt.Sprint("i", i), core.OriginLive, "x"
		if in.From == bossSlack {
			in.OAuthActor = "sl_user_UOWNER"
		}
		if _, _, err := st.AddInbound(in); err != nil {
			t.Fatal(err)
		}
	}
	e.r = New(Options{Access: core.Access{Dir: e.access}, MaxAttempts: 2, Log: log.New(testLog{t}, "", 0)}, st,
		chatIface{e.slack, "slack", fail, check}, chatIface{e.tg, "telegram", fail, check})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	for _, i := range e.r.ifaces {
		go func() { e.r.deliver(ctx, i); done <- struct{}{} }()
	}
	t.Cleanup(func() { cancel(); <-done; <-done; st.Close() })
	return e
}

type testLog struct{ t *testing.T }

func (l testLog) Write(p []byte) (int, error) {
	l.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

// put stores out and waits until nothing is left to deliver.
func (e *failoverEnv) put(out core.Outbound) store.Receipt {
	e.t.Helper()
	id, err := e.st.Enqueue(out)
	if err != nil {
		e.t.Fatal(err)
	}
	e.r.wake(out.Conv.Interface)
	eventuallyTrue(e.t, "delivery settled", func() bool { n, err := e.st.Undelivered(); return err == nil && n == 0 })
	rc, _, err := e.st.OutboundReceipt(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return rc
}

func drain(ch chan core.Outbound) (out []core.Outbound) {
	for {
		select {
		case o := <-ch:
			out = append(out, o)
		default:
			return out
		}
	}
}

func ownerRow() core.Outbound {
	out := core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: "Dcolleague", Thread: "2.2"}, ReplyTo: "2.3", TurnID: 7, SlackOwnerTag: true,
		Reactions: []core.Reaction{{MsgID: "2.3", Emoji: "eyes"}}, Text: "MEL-1 done: shipped"}
	p := bossSlack
	p.SlackUserID = "UOWNER" // as newFailover's private chat
	out.SetFailover(p)
	return out
}

func TestFailoverToOwnersSlackDM(t *testing.T) {
	e := newFailover(t, failing("slack/Dcolleague"))
	if rc := e.put(ownerRow()); rc.State != store.OutSent {
		t.Fatalf("receipt %+v", rc)
	}
	got := drain(e.slack.out)
	if len(got) != 1 || len(drain(e.tg.out)) != 0 {
		t.Fatalf("deliveries %+v", got)
	}
	out := got[0]
	want(t, out, "Could not deliver this to slack Dcolleague: slack: channel_not_found.", "— heimdall", "MEL-1 done: shipped")
	if out.Conv != (core.ConvKey{Interface: "slack", Chat: "Downer"}) || out.ReplyTo != "" || out.SlackOwnerTag || out.TurnID != 0 || out.Reactions != nil {
		t.Fatalf("the copy carries the original conversation: %+v", out)
	}
}

// Slack itself is down for the owner: the second hop is Telegram.
func TestFailoverSecondHopIsTelegram(t *testing.T) {
	e := newFailover(t, failing("slack/Dcolleague", "slack/Downer"))
	if rc := e.put(ownerRow()); rc.State != store.OutSent {
		t.Fatalf("receipt %+v", rc)
	}
	got := drain(e.tg.out)
	if len(got) != 1 || len(drain(e.slack.out)) != 0 {
		t.Fatalf("deliveries %+v", got)
	}
	want(t, got[0], "slack Downer", "MEL-1 done: shipped")
}

// A private copy is sent to the owner's Slack DM only while the live check
// says it is theirs: an account they left gets nothing, and the copy goes on
// to Telegram. A check that cannot be made yet is retried, never skipped.
func TestPrivateCopyIsCheckedBeforeItIsSent(t *testing.T) {
	for name, tc := range map[string]struct {
		check func(calls int) error
		iface string
	}{
		"theirs":      {func(int) error { return nil }, "slack"},
		"not theirs":  {func(int) error { return PermanentError{errors.New("slack: no longer the owner's private chat")} }, "telegram"},
		"unknown yet": {func(int) error { return errors.New("slack: lookup failed") }, "telegram"}, // MaxAttempts
		"known later": {func(n int) error {
			if n == 1 {
				return errors.New("slack: lookup failed")
			}
			return nil
		}, "slack"},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			e := newCheckedFailover(t, failing("slack/Dcolleague"), func(key, chat string) error {
				if calls++; key != bossSlack.Key() || chat != "Downer" {
					t.Errorf("checked %s in %s", key, chat)
				}
				return tc.check(calls)
			})
			if rc := e.put(ownerRow()); rc.State != store.OutSent {
				t.Fatalf("receipt %+v", rc)
			}
			slack, tg := drain(e.slack.out), drain(e.tg.out)
			got := map[string][]core.Outbound{"slack": slack, "telegram": tg}
			if len(slack)+len(tg) != 1 || len(got[tc.iface]) != 1 {
				t.Fatalf("deliveries: slack %+v, telegram %+v", slack, tg)
			}
		})
	}
}

// A notice bound to a DM that is no longer the owner's fails over too, its
// caption row included: neither is sent there.
func TestBoundRowsAreChecked(t *testing.T) {
	stale := func(key, chat string) error { return PermanentError{errors.New("stale")} }
	e := newCheckedFailover(t, nil, stale)
	row := ownerRow()
	row.Conv, row.PrivateTo = core.ConvKey{Interface: "slack", Chat: "Downer"}, bossSlack.Key()
	if rc := e.put(row); rc.State != store.OutSent {
		t.Fatalf("receipt %+v", rc)
	}
	if got := drain(e.tg.out); len(got) != 1 || len(drain(e.slack.out)) != 0 {
		t.Fatalf("deliveries %+v", got)
	}
	iface := noCaption{newFakeIface()}
	r := New(Options{Log: log.New(testLog{t}, "", 0)}, e.st, iface)
	split := r.splitCaptions([]core.Outbound{{Conv: core.ConvKey{Interface: iface.Name(), Chat: "D"}, PrivateTo: bossSlack.Key(), Failover: row.Failover, FailoverMember: row.FailoverMember, FailoverTeam: row.FailoverTeam, File: &core.File{Caption: "long"}}})
	if len(split) != 2 || split[1].PrivateTo != bossSlack.Key() || split[1].FailoverMember != "UOWNER" || split[1].FailoverTeam != "T" {
		t.Fatalf("%+v", split)
	}
}

type noCaption struct{ *fakeIface }

func (noCaption) CaptionFits(string) bool { return false }

// The owner is listed only by Slack member ID, with no email alias: the
// binding their private chat was verified with still finds both chats.
func TestFailoverOfAMemberIDOwner(t *testing.T) {
	identities := func(e *failoverEnv) {
		e.t.Setenv("ADMIN_USER_IDS", "UOWNER")
		if err := os.WriteFile(filepath.Join(e.access, "identities.json"), []byte(`{"principals":{"boss":{"aliases":["sl_user_UOWNER","tg_user_1"]}}}`), 0o600); err != nil {
			e.t.Fatal(err)
		}
	}
	e := newFailover(t, failing("slack/Dcolleague"))
	identities(e)
	if rc := e.put(ownerRow()); rc.State != store.OutSent {
		t.Fatalf("receipt %+v", rc)
	}
	if got := drain(e.slack.out); len(got) != 1 || got[0].Conv.Chat != "Downer" {
		t.Fatalf("deliveries %+v", got)
	}
	e = newFailover(t, failing("slack/Dcolleague", "slack/Downer"))
	identities(e)
	if rc := e.put(ownerRow()); rc.State != store.OutSent {
		t.Fatalf("receipt %+v", rc)
	}
	if got := drain(e.tg.out); len(got) != 1 {
		t.Fatalf("deliveries %+v", got)
	}
}

// Another member who inherits the owner's email, an owner too, has no chat
// of the former account's: their reply or file fails where it was sent.
func TestFailoverOfAnInheritedEmail(t *testing.T) {
	for name, identities := range map[string]string{
		"linked by email":  `{"principals":{"owner@example.test":{"aliases":["tg_user_1"]}}}`,
		"linked by member": `{"principals":{"former":{"aliases":["sl_user_UOWNER","tg_user_1"]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newFailover(t, failing("slack/Dcolleague"))
			if err := os.WriteFile(filepath.Join(e.access, "identities.json"), []byte(identities), 0o600); err != nil {
				t.Fatal(err)
			}
			heir := bossSlack
			heir.SlackUserID = "UNEW"
			row := ownerRow()
			row.SetFailover(heir)
			if rc := e.put(row); rc.State != store.OutFailed {
				t.Fatalf("receipt %+v", rc)
			}
			row.Text, row.Reactions, row.File = "", nil, &core.File{Path: filepath.Join(t.TempDir(), "r.txt"), Name: "r.txt"}
			if rc := e.put(row); rc.State != store.OutFailed {
				t.Fatalf("receipt %+v", rc)
			}
			if got := append(drain(e.slack.out), drain(e.tg.out)...); len(got) != 0 {
				t.Fatalf("sent to the former member: %+v", got)
			}
		})
	}
}

// A lost file's failure and its warning are one write: neither is recorded
// without the other, and recording it again adds no second warning.
func TestLostFileIsSaidAtomically(t *testing.T) {
	e := newFailover(t, nil)
	row := ownerRow()
	row.Conv.Interface = "elsewhere" // not delivered here: the outcome is recorded directly
	row.Tried = []string{"slack/Downer", "telegram/1"}
	path := filepath.Join(t.TempDir(), "r.txt")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	row.Text, row.Reactions, row.File = "", nil, &core.File{Path: path}
	id, err := e.st.Enqueue(row)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+e.db+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER crash BEFORE INSERT ON outbound BEGIN SELECT RAISE(ABORT,'crash'); END`); err != nil {
		t.Fatal(err)
	}
	stored := store.OutboundRow{ID: id, Outbound: row}
	if err := e.r.failed(stored, errGone, "gone"); err == nil || !strings.Contains(err.Error(), "crash") {
		t.Fatalf("want the injected failure, got %v", err)
	}
	if rc, _, _ := e.st.OutboundReceipt(id); rc.State != store.OutPending {
		t.Fatalf("failed without its warning: %+v", rc)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TRIGGER crash`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := e.r.failed(stored, errGone, "gone"); err != nil {
			t.Fatal(err)
		}
		var warnings int
		if err := db.QueryRow(`SELECT count(*) FROM outbound WHERE iface='elsewhere' AND text='⚠ A file could not be delivered. — heimdall'`).Scan(&warnings); err != nil || warnings != 1 {
			t.Fatalf("%d warnings, %v", warnings, err)
		}
		if rc, _, _ := e.st.OutboundReceipt(id); rc.State != store.OutFailed {
			t.Fatalf("receipt %+v", rc)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file kept: %v", err)
	}
}

// A file nobody could be sent is said so where it was last tried, once.
func TestLostFileIsSaid(t *testing.T) {
	e := newFailover(t, func(out core.Outbound) error {
		if out.File != nil {
			return errGone
		}
		return nil
	})
	row := ownerRow()
	row.Text, row.Reactions, row.File = "", nil, &core.File{Path: filepath.Join(t.TempDir(), "r.txt"), Name: "r.txt"}
	if rc := e.put(row); rc.State != store.OutFailed {
		t.Fatalf("receipt %+v", rc)
	}
	var got []core.Outbound
	eventuallyTrue(t, "notice", func() bool {
		got = append(got, append(drain(e.slack.out), drain(e.tg.out)...)...)
		return len(got) == 1
	})
	if got[0].File != nil || got[0].Conv.Interface != "telegram" || got[0].Text != "⚠ A file could not be delivered. — heimdall" {
		t.Fatalf("%+v", got)
	}
}

// Start-up removes old outbox copies, never one a reply still has to send.
func TestPruneOutboxKeepsQueuedFiles(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dir := t.TempDir()
	r := New(Options{OutboxDir: dir, Log: log.New(testLog{t}, "", 0)}, st)
	for name, age := range map[string]time.Duration{"queued": 8 * 24 * time.Hour, "orphan": 8 * 24 * time.Hour, "recent": time.Hour} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, time.Now(), time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	// The private copy of a failed file row, not delivered yet.
	row := ownerRow()
	row.File = &core.File{Path: filepath.Join(dir, "queued")}
	id, err := st.Enqueue(row)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FailOver(id, "gone", []core.Outbound{row}); err != nil {
		t.Fatal(err)
	}
	left := func() (names []string) {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	r.pruneOutbox()
	if got := left(); !slices.Equal(got, []string{"queued", "recent"}) {
		t.Fatalf("left %q", got)
	}
	if err := st.Sent(id + 1); err != nil {
		t.Fatal(err)
	}
	r.pruneOutbox()
	if got := left(); !slices.Equal(got, []string{"recent"}) {
		t.Fatalf("left %q", got)
	}
	st.Close() // unreadable: nothing is removed
	old := filepath.Join(dir, "recent")
	if err := os.Chtimes(old, time.Now(), time.Now().Add(-8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	r.pruneOutbox()
	if got := left(); !slices.Equal(got, []string{"recent"}) {
		t.Fatalf("left %q", got)
	}
}

// Each private chat is tried once: when all fail, the receipt fails.
func TestFailoverNeverLoops(t *testing.T) {
	tries := map[string]int{}
	e := newFailover(t, failing("slack/Dcolleague", "slack/Downer", "telegram/1"))
	if rc := e.put(ownerRow()); rc.State != store.OutFailed || !strings.Contains(rc.Error, "channel_not_found") {
		t.Fatalf("receipt %+v", rc)
	}
	for id := int64(1); id <= 4; id++ {
		if rc, ok, _ := e.st.OutboundReceipt(id); ok {
			tries[rc.State]++
		}
	}
	if tries[store.OutFailed] != 3 || len(tries) != 1 {
		t.Fatalf("rows %v, want 3 failed", tries)
	}
}

// A notice already going to the owner's Slack DM, in any thread, does not
// go there again.
func TestFailoverSkipsItsOwnChat(t *testing.T) {
	e := newFailover(t, failing("slack/Downer"))
	row := ownerRow()
	row.Conv = core.ConvKey{Interface: "slack", Chat: "Downer", Thread: "9.9"}
	if rc := e.put(row); rc.State != store.OutSent {
		t.Fatalf("receipt %+v", rc)
	}
	if got := drain(e.tg.out); len(got) != 1 || len(drain(e.slack.out)) != 0 {
		t.Fatalf("deliveries %+v", got)
	}
}

// Transient failures fail over only once the attempts are used up.
func TestFailoverAfterExhaustedAttempts(t *testing.T) {
	e := newFailover(t, func(out core.Outbound) error {
		if out.Conv.Chat == "Dcolleague" {
			return errors.New("timeout")
		}
		return nil
	})
	if rc := e.put(ownerRow()); rc.State != store.OutSent {
		t.Fatalf("receipt %+v", rc)
	}
	if got := drain(e.slack.out); len(got) != 1 || got[0].Conv.Chat != "Downer" {
		t.Fatalf("deliveries %+v", got)
	}
}

// The file lives until its copy is sent, or until no copy is left to try.
func TestFailoverKeepsTheFile(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fails []string
		state string
	}{
		{"copy sent", []string{"slack/Dcolleague"}, store.OutSent},
		{"second copy sent", []string{"slack/Dcolleague", "slack/Downer"}, store.OutSent},
		{"all failed", []string{"slack/Dcolleague", "slack/Downer", "telegram/1"}, store.OutFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "r.txt")
			if err := os.WriteFile(path, []byte("report"), 0o600); err != nil {
				t.Fatal(err)
			}
			e := newFailover(t, func(out core.Outbound) error {
				if _, err := os.Stat(path); out.File != nil && err != nil {
					t.Errorf("file gone before %s: %v", out.Conv, err)
				}
				return failing(tc.fails...)(out)
			})
			row := ownerRow()
			row.Text, row.Reactions, row.File = "", nil, &core.File{Path: path, Name: "r.txt", Caption: "the *report*"}
			if rc := e.put(row); rc.State != tc.state {
				t.Fatalf("receipt %+v", rc)
			}
			sent := append(drain(e.slack.out), drain(e.tg.out)...)
			if tc.state == store.OutSent {
				if len(sent) != 1 || sent[0].File == nil || !strings.Contains(sent[0].File.Caption, "Could not deliver") || !strings.HasSuffix(sent[0].File.Caption, "the *report*") {
					t.Fatalf("sent %+v", sent)
				}
			} else if len(sent) != 0 {
				t.Fatalf("sent %+v", sent)
			}
			eventuallyTrue(t, "file removed at the end", func() bool { _, err := os.Stat(path); return os.IsNotExist(err) })
		})
	}
}

func TestNeverFailsOver(t *testing.T) {
	for name, tc := range map[string]struct {
		row   func(*core.Outbound)
		cause error
	}{
		"unmarked (employee)":                {row: func(o *core.Outbound) { o.Failover = "" }},
		"marked non-owner":                   {row: func(o *core.Outbound) { o.Failover, o.FailoverMember = "slack:emp@example.test", "UEMP" }},
		"Slack watch row":                    {row: func(o *core.Outbound) { o.SlackOwnerMention, o.SlackWatch = "U1", core.SlackWatchRef{Revision: 3} }},
		"Slack watch ref only":               {row: func(o *core.Outbound) { o.SlackWatch = core.SlackWatchRef{Revision: 3} }},
		"watch revoked":                      {cause: PermanentError{core.ErrSlackWatchRevoked}},
		"owner replied":                      {cause: PermanentError{fmt.Errorf("thread: %w", core.ErrSlackOwnerReplied)}},
		"reaction only":                      {row: func(o *core.Outbound) { o.Text = "" }},
		"file may be sent":                   {row: func(o *core.Outbound) { o.Text, o.File = "", &core.File{Path: "/nonexistent/r.txt", Name: "r.txt"} }, cause: PermanentError{fmt.Errorf("%w: gone", core.ErrFileMaybeSent)}},
		"file may be sent, attempts used up": {row: func(o *core.Outbound) { o.Text, o.File = "", &core.File{Path: "/nonexistent/r.txt", Name: "r.txt"} }, cause: fmt.Errorf("%w: timeout", core.ErrFileMaybeSent)},
		"file may be sent, stored": {row: func(o *core.Outbound) {
			o.Text, o.File = "", &core.File{Path: "/nonexistent/r.txt", Name: "r.txt", MaybeSent: true}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cause := error(errGone)
			if tc.cause != nil {
				cause = tc.cause
			}
			e := newFailover(t, func(out core.Outbound) error {
				if out.Conv.Chat == "Dcolleague" {
					return cause
				}
				return nil
			})
			row := ownerRow()
			if tc.row != nil {
				tc.row(&row)
			}
			if rc := e.put(row); rc.State != store.OutFailed {
				t.Fatalf("receipt %+v", rc)
			}
			if got := append(drain(e.slack.out), drain(e.tg.out)...); len(got) != 0 {
				t.Fatalf("failed over: %+v", got)
			}
		})
	}
}

// With the access files unreadable nobody is known to be an owner: the row
// waits, its file kept, instead of failing without a copy.
func TestFailoverWaitsForTheAccessFiles(t *testing.T) {
	e := newFailover(t, nil)
	if err := os.Remove(filepath.Join(e.access, "identities.json")); err != nil {
		t.Fatal(err)
	}
	row := ownerRow()
	row.Conv.Interface = "elsewhere" // not delivered here: the outcome is recorded directly
	path := filepath.Join(t.TempDir(), "r.txt")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	row.File = &core.File{Path: path}
	id, err := e.st.Enqueue(row)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.r.failed(store.OutboundRow{ID: id, Outbound: row}, errGone, "gone"); err != nil {
		t.Fatal(err)
	}
	if rc, _, _ := e.st.OutboundReceipt(id); rc.State != store.OutPending || rc.Error != "gone" {
		t.Fatalf("receipt %+v", rc)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

// An owner's turn marks its reply and files; an employee's marks nothing.
func TestTurnRepliesAreMarked(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp"}, "omp")
	e.stop()
	stopOnce.Delete(e.st)
	e.wrap = func(f *fakeIface) Interface { f.files.Store(true); return f }
	e.start()
	for who, key := range map[string]string{owner: owner, employee: ""} {
		e.send(who, "c-"+who, "FINISH WRITE=a.txt:hello")
		text, file := e.reply(), e.reply()
		if text.Failover != key || file.File == nil || file.Failover != key {
			t.Fatalf("%s: reply %q, file %q", who, text.Failover, file.Failover)
		}
	}
}

// A scheduled owner run's reply and files are an owner turn's too.
func TestScheduledRepliesAreMarked(t *testing.T) {
	e := schedEnv(t, []string{"omp"}, "omp")
	e.f.files.Store(true)
	id := e.addJob(`{"name":"files","schedule":{"every":"1h"},"to":"tg:-100","prompt":"report WRITE=a.txt:hello","expect":{"files":1}}`)
	e.ask(ownerDM, "!job run "+id)
	text, file := e.reply(), e.reply()
	if text.Conv != group || text.Failover != tgOwner.Key() || file.File == nil || file.Failover != tgOwner.Key() {
		t.Fatalf("%+v %+v", text, file)
	}
}
