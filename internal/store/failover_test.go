package store

import (
	"path/filepath"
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
	if _, err := s.OwnerDM(p.Key()); err == nil {
		t.Fatal("a private chat from nowhere")
	}
	for id, in := range map[string]core.Inbound{
		"1": {Conv: core.ConvKey{Interface: "slack", Chat: "Downer", Thread: "1.1"}, Private: true},
		"2": {Conv: core.ConvKey{Interface: "slack", Chat: "Dcolleague", Thread: "2.2"}},
	} {
		in.MsgID, in.From, in.Origin, in.Text = id, p, core.OriginLive, "x"
		if _, _, err := s.AddInbound(in); err != nil {
			t.Fatal(err)
		}
	}
	if k, err := s.OwnerDM(p.Key()); err != nil || k != (core.ConvKey{Interface: "slack", Chat: "Downer"}) {
		t.Fatalf("%+v %v", k, err)
	}
}
