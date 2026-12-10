package store

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/misunders2d/heimdall/internal/core"
)

func failoverStore(t *testing.T) (s *Store, origin core.Outbound, copy func(string) core.Outbound) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	origin = core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: "Gteam", Thread: "1.1"}, Text: "done", Failover: "slack:owner@example.test"}
	return s, origin, func(chat string) core.Outbound {
		return core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: chat}, Text: "copy", Failover: origin.Failover, Tried: []string{"slack/Gteam"}}
	}
}

// A failed row's receipt is its private copy's, hop by hop: sent once any
// copy is sent, failed only once the last one failed.
func TestOutboundReceiptFollowsFailover(t *testing.T) {
	s, origin, copyTo := failoverStore(t)
	id, err := s.EnqueueEffect("MEL-1/accepted/1", origin)
	if err != nil {
		t.Fatal(err)
	}
	state := func(want, wantErr string) Receipt {
		t.Helper()
		rc, ok, err := s.OutboundReceipt(id)
		if err != nil || !ok || rc.State != want || !strings.Contains(rc.Error, wantErr) {
			t.Fatalf("receipt %+v %v %v, want %s %q", rc, ok, err, want, wantErr)
		}
		return rc
	}
	row, ok, err := s.NextOutbound("slack")
	if err != nil || !ok || row.Failover != origin.Failover {
		t.Fatalf("marker lost: %+v %v", row, err)
	}
	if err := s.FailOver(id, "channel_not_found", []core.Outbound{copyTo("Downer"), copyTo("Downer")}); err != nil {
		t.Fatal(err)
	}
	state(OutPending, "")
	first, ok, err := s.NextOutbound("slack")
	if err != nil || !ok || first.ID <= id || first.Failover != origin.Failover || len(first.Tried) != 1 {
		t.Fatalf("copy %+v %v %v", first, ok, err)
	}
	// Recorded again after an unclear commit: no second copy.
	if err := s.FailOver(id, "channel_not_found", []core.Outbound{copyTo("Downer")}); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Undelivered(); n != 2 {
		t.Fatalf("%d copies queued, want 2", n)
	}
	if err := s.FailOver(first.ID, "account_inactive", []core.Outbound{copyTo("Dother")}); err != nil {
		t.Fatal(err)
	}
	state(OutPending, "")
	// The key still names the original row: a repeat never sends it again.
	if again, err := s.EnqueueEffect("MEL-1/accepted/1", origin); err != nil || again != id {
		t.Fatalf("effect key moved: %d %v", again, err)
	}
	last := first.ID + 2 // after the second text row of the first copy
	if err := s.Failed(last, "blocked"); err != nil {
		t.Fatal(err)
	}
	state(OutFailed, "blocked")
	if err := s.Sent(last); err != nil {
		t.Fatal(err)
	}
	if rc := state(OutSent, ""); rc.SentAt == 0 {
		t.Fatal("no sent time")
	}
}

// The failed row and its copy are one transaction: when the copy cannot be
// stored the row is not failed either, and neither is the link.
func TestFailOverIsAtomic(t *testing.T) {
	s, origin, copyTo := failoverStore(t)
	id, err := s.Enqueue(origin)
	if err != nil {
		t.Fatal(err)
	}
	for _, trigger := range []string{
		`CREATE TRIGGER crash BEFORE INSERT ON outbound BEGIN SELECT RAISE(ABORT,'crash'); END`,
		`CREATE TRIGGER crash BEFORE UPDATE OF extra ON outbound BEGIN SELECT RAISE(ABORT,'crash'); END`,
	} {
		if err := s.Sending(id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(trigger); err != nil {
			t.Fatal(err)
		}
		if err := s.FailOver(id, "channel_not_found", []core.Outbound{copyTo("Downer")}); err == nil || !strings.Contains(err.Error(), "crash") {
			t.Fatalf("want the injected failure, got %v", err)
		}
		var rows int
		if err := s.db.QueryRow(`SELECT count(*) FROM outbound`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rc, _, _ := s.OutboundReceipt(id); rc.State != OutSending || rows != 1 {
			t.Fatalf("partly written: %+v, %d rows", rc, rows)
		}
		if _, err := s.db.Exec(`DROP TRIGGER crash`); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.FailOver(id, "channel_not_found", []core.Outbound{copyTo("Downer")}); err != nil {
		t.Fatal(err)
	}
	if rc, _, _ := s.OutboundReceipt(id); rc.State != OutPending {
		t.Fatalf("receipt %+v", rc)
	}
}

// The marker is in the extra JSON: no schema step, so an older Heimdall
// still opens the database.
func TestFailoverNeedsNoSchemaStep(t *testing.T) {
	s, _, _ := failoverStore(t)
	var columns int
	if err := s.db.QueryRow(`SELECT count(*) FROM pragma_table_info('outbound')`).Scan(&columns); err != nil || columns != 13 {
		t.Fatalf("outbound has %d columns (%v)", columns, err)
	}
}

// The owner's private chat is the one they wrote to the bot in, at its top
// level on Slack; a chat of theirs with anyone else never counts.
func TestOwnerDM(t *testing.T) {
	s, _, _ := failoverStore(t)
	p := core.SlackPrincipal("owner@example.test", "T", "Owner")
	if _, err := s.OwnerDM(p); err == nil {
		t.Fatal("a private chat from nowhere")
	}
	for id, in := range map[string]core.Inbound{
		"1": {Conv: core.ConvKey{Interface: "slack", Chat: "Downer", Thread: "1.1"}, Private: true},
		"2": {Conv: core.ConvKey{Interface: "slack", Chat: "Dcolleague", Thread: "2.2"}},
	} {
		in.MsgID, in.From, in.Origin, in.Text, in.OAuthActor = id, p, core.OriginLive, "x", "sl_user_UOLD"
		if _, _, err := s.AddInbound(in); err != nil {
			t.Fatal(err)
		}
	}
	dm := core.ConvKey{Interface: "slack", Chat: "Downer"}
	if k, err := s.OwnerDM(p); err == nil {
		t.Fatalf("%+v for an unknown account", k)
	}
	p.SlackUserID = "UOLD"
	if k, err := s.OwnerDM(p); err != nil || k != dm {
		t.Fatalf("%+v %v", k, err)
	}
	p.Name = "" // not read back
	if chats, err := s.PrivateChats(); err != nil || len(chats) != 1 || chats[0] != (PrivateChat{p, dm}) {
		t.Fatalf("%+v %v", chats, err)
	}
	// The owner's email moved to a new Slack account: the old account's chat
	// is nobody's until they write from the new one.
	p.SlackUserID = "UNEW"
	if k, err := s.OwnerDM(p); err == nil {
		t.Fatalf("the old account's chat %+v", k)
	}
	if _, _, err := s.AddInbound(core.Inbound{Conv: core.ConvKey{Interface: "slack", Chat: "Dnew", Thread: "3.3"}, Private: true, MsgID: "3", From: p, Origin: core.OriginLive, Text: "x", OAuthActor: "sl_user_UNEW"}); err != nil {
		t.Fatal(err)
	}
	if k, err := s.OwnerDM(p); err != nil || k != (core.ConvKey{Interface: "slack", Chat: "Dnew"}) {
		t.Fatalf("%+v %v", k, err)
	}
}

// A message waiting across a restart keeps the Slack member it was verified
// as: its sender still gets no chat of the email's former account.
func TestOwnerDMAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	p := core.SlackPrincipal("owner@example.test", "T", "Owner")
	add := func(id, chat, member string, private bool) {
		t.Helper()
		from := p
		from.SlackUserID = member
		if _, _, err := s.AddInbound(core.Inbound{Conv: core.ConvKey{Interface: "slack", Chat: chat, Thread: id}, MsgID: id, From: from, Private: private, Origin: core.OriginLive, Text: "!work add MEL-1 X", OAuthActor: "sl_user_" + member}); err != nil {
			t.Fatal(err)
		}
	}
	add("1", "Dold", "UOLD", true)
	if err := s.SetInbound(1, InDone, ""); err != nil {
		t.Fatal(err)
	}
	add("2", "Cteam", "UNEW", false)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.Pending()
	if err != nil || len(rows) != 1 || rows[0].From.SlackUserID != "UNEW" {
		t.Fatalf("%+v %v", rows, err)
	}
	if k, err := s.OwnerDM(rows[0].From); err == nil {
		t.Fatalf("the old account's chat %+v", k)
	}
	add("3", "Dnew", "UNEW", true)
	if k, err := s.OwnerDM(rows[0].From); err != nil || k.Chat != "Dnew" {
		t.Fatalf("%+v %v", k, err)
	}
	// Both accounts' chats stay known, the newest first.
	if chats, err := s.PrivateChats(); err != nil || len(chats) != 2 || chats[0].Principal.SlackUserID != "UNEW" || chats[1].Principal.SlackUserID != "UOLD" {
		t.Fatalf("%+v %v", chats, err)
	}
}

// The owner's account is stored with the reply, its effect row included.
func TestFailoverAccountIsStored(t *testing.T) {
	s, origin, _ := failoverStore(t)
	p := core.SlackPrincipal("owner@example.test", "T", "")
	p.SlackUserID = "UOWNER"
	origin.SetFailover(p)
	id, err := s.Enqueue(origin)
	if err != nil {
		t.Fatal(err)
	}
	for _, effect := range []bool{false, true} {
		if effect {
			if err := s.Sent(id); err != nil {
				t.Fatal(err)
			}
			if _, err := s.EnqueueEffect("k", origin); err != nil {
				t.Fatal(err)
			}
		}
		row, ok, err := s.NextOutbound("slack")
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		if got, ok := row.FailoverOwner(); !ok || !got.SameAccount(p) {
			t.Fatalf("effect %v: %+v", effect, got)
		}
	}
}

// A malformed link, or a chain longer than any real one, is a failed
// reply, never an error (its waiter would retry forever), and such a row can
// still be failed over.
func TestMalformedFallbackLinks(t *testing.T) {
	s, origin, copyTo := failoverStore(t)
	for _, link := range []string{`'nope'`, `'7'`, `1.5`, `1e30`, `json('[2]')`, `json('{}')`, `-3`, `1`} {
		id, err := s.Enqueue(origin)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE outbound SET extra=json_set(extra,'$.fallback',`+link+`),state=?,error='gone' WHERE id=?`, OutFailed, id); err != nil {
			t.Fatal(err)
		}
		if rc, ok, err := s.OutboundReceipt(id); err != nil || !ok || rc.State != OutFailed || !strings.Contains(rc.Error, "gone (invalid private copy link)") {
			t.Fatalf("link %s: %+v %v %v", link, rc, ok, err)
		}
		if link == `1` {
			continue
		}
		if err := s.FailOver(id, "gone", []core.Outbound{copyTo("Downer")}); err != nil {
			t.Fatalf("link %s: %v", link, err)
		}
		if rc, _, err := s.OutboundReceipt(id); err != nil || rc.State != OutPending {
			t.Fatalf("link %s: %+v %v", link, rc, err)
		}
	}
	// Nor does one stop its row, or those behind it, from being delivered.
	stuck, err := s.Enqueue(core.Outbound{Conv: core.ConvKey{Interface: "elsewhere", Chat: "c"}, Text: "x", Failover: origin.Failover})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE outbound SET extra=json_set(extra,'$.fallback','nope') WHERE id=?`, stuck); err != nil {
		t.Fatal(err)
	}
	if row, ok, err := s.NextOutbound("elsewhere"); err != nil || !ok || row.ID != stuck {
		t.Fatalf("%+v %v %v", row, ok, err)
	}
	// A link to a row that is gone: the failure stands.
	id, err := s.Enqueue(origin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE outbound SET extra=json_set(extra,'$.fallback',id+100000),state=?,error='gone' WHERE id=?`, OutFailed, id); err != nil {
		t.Fatal(err)
	}
	if rc, ok, err := s.OutboundReceipt(id); err != nil || !ok || rc.State != OutFailed {
		t.Fatalf("%+v %v %v", rc, ok, err)
	}
	// A chain past the cap, its last row sent.
	first := int64(0)
	for i := 0; i < maxCopies+3; i++ {
		id, err := s.Enqueue(origin)
		if err != nil {
			t.Fatal(err)
		}
		if first == 0 {
			first = id
		}
		if _, err := s.db.Exec(`UPDATE outbound SET extra=json_set(extra,'$.fallback',id+1),state=?,error='gone' WHERE id=?`, OutFailed, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Sent(first + maxCopies + 2); err != nil {
		t.Fatal(err)
	}
	if rc, ok, err := s.OutboundReceipt(first); err != nil || !ok || rc.State != OutFailed || !strings.Contains(rc.Error, "invalid private copy link") {
		t.Fatalf("long chain: %+v %v %v", rc, ok, err)
	}
	if rc, _, err := s.OutboundReceipt(first + 2); err != nil || rc.State != OutSent {
		t.Fatalf("chain at the cap: %+v %v", rc, err)
	}
}

// The files of replies still to be delivered, in whatever undelivered state.
func TestUndeliveredFiles(t *testing.T) {
	s, origin, _ := failoverStore(t)
	for _, state := range []string{OutPending, OutHeld, OutSending, OutSent, OutFailed} {
		origin.File = &core.File{Path: "/outbox/" + state}
		id, err := s.Enqueue(origin)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE outbound SET state=? WHERE id=?`, state, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO outbound(iface,chat,thread,reply_to,text,extra,state,created_at) VALUES('slack','C','','','x','not json',?,0)`, OutPending); err != nil {
		t.Fatal(err)
	}
	got, err := s.UndeliveredFiles()
	slices.Sort(got)
	if err != nil || !slices.Equal(got, []string{"/outbox/held", "/outbox/pending", "/outbox/sending"}) {
		t.Fatalf("%q %v", got, err)
	}
}
