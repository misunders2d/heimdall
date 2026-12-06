package store

import (
	"path/filepath"
	"testing"

	"github.com/misunders2d/heimdall/internal/core"
)

// Telegram Secretary Mode was removed (owner, 2026-12-06). Rows an older
// version left in its threads (biz<chat> of the owner's DM), stored with
// origin live or secretary, are settled at startup without running,
// resuming, sending or a notice, and never count as the owner's private
// ingress, so private notices keep his real DM.
func TestLegacySecretaryRowsRetired(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	owner := core.Principal{Platform: core.PlatformTelegram, ID: "42"}
	dm := core.ConvKey{Interface: core.PlatformTelegram, Chat: "42"}
	if _, _, err := s.AddInbound(core.Inbound{Conv: dm, MsgID: "1", From: owner, Origin: core.OriginLive, Text: "hi", Private: true}); err != nil {
		t.Fatal(err)
	}
	// As the old adapter wrote them, after the owner's own DM message: a
	// running draft turn, drafts waiting in both stored origins, its reply.
	res, err := s.db.Exec(`INSERT INTO turns(iface,chat,thread,role,principal,started_at,state) VALUES('telegram','42','biz73',?,?,1,?)`, core.RoleOwner, owner.Key(), TurnRunning)
	if err != nil {
		t.Fatal(err)
	}
	turn, _ := res.LastInsertId()
	for i, r := range []struct {
		origin, state string
		turn          any
	}{{core.OriginLive, InRunning, turn}, {core.OriginLive, InPending, nil}, {"secretary", InPending, nil}, {core.OriginLive, InSteering, turn}} {
		if _, err := s.db.Exec(`INSERT INTO inbound(iface,chat,thread,msg_id,platform,user_id,user_name,user_email,user_team,user_key_id,origin,text,received_at,state,private,extra,turn_id) VALUES('telegram','42','biz73',?,'telegram','42','','','','',?,'draft',?,?,1,'',?)`, "biz:73:d."+string(rune('a'+i)), r.origin, 2+i, r.state, r.turn); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO outbound(iface,chat,thread,reply_to,text,state,created_at) VALUES('telegram','42','biz73','','draft reply',?,1)`, OutPending); err != nil {
		t.Fatal(err)
	}
	notice := func(Interrupted) core.Outbound { return core.Outbound{Conv: dm, Text: "interrupted"} }
	rec, err := s.RecoverRuns(notice, func(InboundRow) core.Outbound { return core.Outbound{Conv: dm, Text: "unconfirmed"} })
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Turns)+len(rec.Chat)+len(rec.Unconfirmed) != 0 {
		t.Fatalf("legacy draft recovered: %+v", rec)
	}
	var state string
	if err := s.db.QueryRow(`SELECT state FROM turns WHERE id=?`, turn).Scan(&state); err != nil || state != TurnCancelled {
		t.Fatalf("legacy draft turn %q %v", state, err)
	}
	rows, err := s.Pending()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if core.RetiredSecretaryThread(r.Conv) {
			t.Fatalf("legacy draft still pending: %+v", r)
		}
	}
	var live int
	if err := s.db.QueryRow(`SELECT count(*) FROM inbound WHERE thread='biz73' AND state<>?`, InCancelled).Scan(&live); err != nil || live != 0 {
		t.Fatalf("%d legacy drafts not settled (%v)", live, err)
	}
	var queued int
	if err := s.db.QueryRow(`SELECT count(*) FROM outbound WHERE state IN (?,?,?)`, OutPending, OutHeld, OutSending).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("%d replies or notices still queued (%v)", queued, err)
	}
	if k, ok, err := s.PrivateChat(owner); err != nil || !ok || k != dm {
		t.Fatalf("private chat %+v %v %v, want the owner DM", k, ok, err)
	}
	if _, k, err := s.ControlBinding(owner.Key()); err != nil || k != dm {
		t.Fatalf("control binding %+v %v, want the owner DM", k, err)
	}
	biz := core.ConvKey{Interface: core.PlatformTelegram, Chat: "42", Thread: "biz73"}
	if err := s.ControlOrigin(owner, biz, true); err == nil {
		t.Fatal("a secretary thread counted as a live control origin")
	}
	if err := s.OwnerIngress(biz, []string{owner.Key()}); err == nil {
		t.Fatal("a secretary thread counted as owner ingress")
	}
}
