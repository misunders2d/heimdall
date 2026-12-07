package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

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

// Finding R2-3: a job an older version created in a Secretary thread or
// chat (biz<chat>) is fenced at startup, whatever destination it targets:
// it is paused (a draft is dropped), its pending and running runs are
// cancelled with their messages and turns, its queued replies are failed,
// and a running run is never continued as the owner's. Other jobs keep
// their state.
func TestLegacySecretaryJobsSettledAtStartup(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	owner := core.Principal{Platform: core.PlatformTelegram, ID: "42"}
	principal, _ := json.Marshal(owner)
	job := func(id, chat, thread, state string) {
		if _, err := s.db.Exec(`INSERT INTO jobs(id,name,kind,creator,principal,created_iface,created_chat,created_thread,created_private,def,state,created_at,updated_at) VALUES(?,?,'agent',?,?,'telegram',?,?,1,'{}',?,1,1)`, id, id, owner.Key(), string(principal), chat, thread, state); err != nil {
			t.Fatal(err)
		}
	}
	job("jbizthr", "42", "biz73", JobActive)
	job("jbizcht", "biz73", "", JobActive)
	job("jbizdft", "42", "biz73", JobDraft)
	job("jbizslk", "42", "biz73", JobActive) // targets Slack
	job("jplain1", "42", "", JobActive)
	// Each active job: a pending run handed over (message pending) and a
	// running one cut off by the restart (message and turn running, reply
	// queued for its non-biz target).
	turns := map[string]int64{}
	for _, id := range []string{"jbizthr", "jbizcht", "jbizslk", "jplain1"} {
		// A run's own conversation is on its target's interface.
		target := core.ConvKey{Interface: core.PlatformTelegram, Chat: "-100"}
		if id == "jbizslk" {
			target = core.ConvKey{Interface: core.PlatformSlack, Chat: "C1"}
		}
		conv := core.ConvKey{Interface: target.Interface, Chat: core.SchedChat(id)}
		for _, state := range []string{RunPending, RunRunning} {
			if _, err := s.CreateRun(Run{Job: id, Version: 1, Slot: "manual:" + state, Due: time.Now(), Trigger: "manual", State: RunPending}, "", time.Time{}); err != nil {
				t.Fatal(err)
			}
			runs, _ := s.Runs(RunFilter{Job: id})
			var run Run
			for _, r := range runs {
				if r.Slot == "manual:"+state {
					run = r
				}
			}
			msg := fmt.Sprintf("run:%d:0", run.ID)
			row, err := s.StartRun(run, core.Inbound{Conv: conv, MsgID: msg, From: owner, Origin: core.OriginScheduled, Text: "check", At: time.Now(),
				Run: &core.ScheduledRun{Job: id, Run: run.ID, Target: target}})
			if err != nil {
				t.Fatal(err)
			}
			if state == RunPending {
				// Handed over, not yet started: the run row is running, its
				// message pending. Model the due loop's still-pending run too.
				if _, err := s.db.Exec(`UPDATE job_runs SET state=? WHERE id=?`, RunPending, run.ID); err != nil {
					t.Fatal(err)
				}
				continue
			}
			tid, err := s.StartTurn(conv, core.RoleOwner, owner.Key(), msg, []int64{row.ID}, "")
			if err != nil {
				t.Fatal(err)
			}
			turns[id] = tid
			if _, err := s.Enqueue(core.Outbound{TurnID: tid, Conv: target, Text: "job reply " + id}); err != nil {
				t.Fatal(err)
			}
		}
	}
	rec, err := s.RecoverRuns(func(Interrupted) core.Outbound { return core.Outbound{} }, func(InboundRow) core.Outbound { return core.Outbound{} })
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range rec.Chat {
		if c.Turn == turns["jbizthr"] || c.Turn == turns["jbizcht"] || c.Turn == turns["jbizslk"] {
			t.Fatalf("legacy job's run continued as the owner's: %+v", c)
		}
	}
	for _, it := range rec.Turns {
		if it.Turn == turns["jbizthr"] || it.Turn == turns["jbizcht"] || it.Turn == turns["jbizslk"] {
			t.Fatalf("legacy job's run interrupted with a notice: %+v", it)
		}
	}
	for id, want := range map[string]string{"jbizthr": JobPaused, "jbizcht": JobPaused, "jbizslk": JobPaused, "jplain1": JobActive} {
		j, ok, err := s.Job(id)
		if err != nil || !ok || j.State != want {
			t.Fatalf("job %s: %s (%s) %v, want %s", id, j.State, j.Reason, err, want)
		}
	}
	if j, ok, _ := s.Job("jbizdft"); ok && j.State != JobDeleted {
		t.Fatalf("legacy draft %s", j.State)
	}
	for _, id := range []string{"jbizthr", "jbizcht", "jbizslk"} {
		runs, _ := s.Runs(RunFilter{Job: id})
		for _, r := range runs {
			if r.State != RunCancelled {
				t.Fatalf("legacy job %s run %+v", id, r)
			}
		}
		var open int
		if err := s.db.QueryRow(`SELECT count(*) FROM inbound WHERE chat=? AND state<>?`, core.SchedChat(id), InCancelled).Scan(&open); err != nil || open != 0 {
			t.Fatalf("legacy job %s: %d messages not settled (%v)", id, open, err)
		}
		var state string
		if err := s.db.QueryRow(`SELECT state FROM turns WHERE id=?`, turns[id]).Scan(&state); err != nil || state != TurnCancelled {
			t.Fatalf("legacy job %s turn %q %v", id, state, err)
		}
		var queued int
		if err := s.db.QueryRow(`SELECT count(*) FROM outbound WHERE text=? AND state IN (?,?,?)`, "job reply "+id, OutPending, OutHeld, OutSending).Scan(&queued); err != nil || queued != 0 {
			t.Fatalf("legacy job %s: %d replies queued (%v)", id, queued, err)
		}
	}
	runs, _ := s.Runs(RunFilter{Job: "jplain1"})
	for _, r := range runs {
		if r.State == RunCancelled {
			t.Fatalf("ordinary job's run cancelled: %+v", r)
		}
	}
	var queued int
	if err := s.db.QueryRow(`SELECT count(*) FROM outbound WHERE text='job reply jplain1' AND state=?`, OutPending).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("ordinary job's reply: %d queued (%v)", queued, err)
	}
}

// Finding R3-1: a legacy Secretary job's notify, watch and notice rows
// carry no turn: they are tagged with the job in outbound.extra and
// cancelled at startup by that tag. Untagged rows an older version queued
// for such a job (no turn_id, no job_id) are cancelled when they went to
// the job's target as one of its runs ended; an unrelated live row in the
// same conversation, and every other job's row, stay queued.
func TestLegacySecretaryJobOutboundSettledAtStartup(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	owner := core.Principal{Platform: core.PlatformTelegram, ID: "42"}
	principal, _ := json.Marshal(owner)
	job := func(id, thread, def string) {
		if _, err := s.db.Exec(`INSERT INTO jobs(id,name,kind,creator,principal,created_iface,created_chat,created_thread,created_private,def,state,created_at,updated_at) VALUES(?,?,'notify',?,?,'telegram','42',?,1,?,?,1,1)`, id, id, owner.Key(), string(principal), thread, def, JobActive); err != nil {
			t.Fatal(err)
		}
	}
	job("jbiznot", "biz73", `{"kind":"notify","to":"slack:C1","text":"ping"}`)
	job("jplain1", "", `{"kind":"notify","to":"slack:C1","text":"pong"}`)
	slack := core.ConvKey{Interface: core.PlatformSlack, Chat: "C1"}

	// Tagged: settled by this version (notify text and its notice).
	for _, id := range []string{"jbiznot", "jplain1"} {
		if _, err := s.CreateRun(Run{Job: id, Version: 1, Slot: "manual:tag", Due: time.Now(), Trigger: "manual", State: RunPending}, "", time.Time{}); err != nil {
			t.Fatal(err)
		}
		runs, _ := s.Runs(RunFilter{Job: id})
		if err := s.EndRun(RunEnd{ID: runs[0].ID, Job: id, State: RunOK}, core.Outbound{Conv: slack, Text: "tagged " + id}, core.Outbound{Conv: core.ConvKey{Interface: core.PlatformTelegram, Chat: "42"}, Text: "notice " + id}); err != nil {
			t.Fatal(err)
		}
	}
	var tag string
	if err := s.db.QueryRow(`SELECT json_extract(extra,'$.job_id') FROM outbound WHERE text='tagged jbiznot'`).Scan(&tag); err != nil || tag != "jbiznot" {
		t.Fatalf("notify row tag %q %v", tag, err)
	}

	// Untagged, as an older version queued them: the legacy job's run ended
	// at 5000 with its notify text queued; an unrelated live reply to the
	// same Slack conversation long after; a live turn's reply.
	if _, err := s.db.Exec(`INSERT INTO job_runs(job_id,version,slot,due_at,trigger,state,ended_at) VALUES('jbiznot',1,'old',4000,'schedule',?,5000)`, RunOK); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct {
		text, extra string
		at          int64
	}{{"old ping", "", 5001}, {"live reply", "", 900000}, {"turn reply", `{"turn_id":999}`, 5002}} {
		if _, err := s.db.Exec(`INSERT INTO outbound(iface,chat,thread,reply_to,text,extra,state,created_at) VALUES('slack','C1','','',?,?,?,?)`, r.text, r.extra, OutPending, r.at); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RecoverRuns(func(Interrupted) core.Outbound { return core.Outbound{} }, func(InboundRow) core.Outbound { return core.Outbound{} }); err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]string{
		"tagged jbiznot": OutFailed, "notice jbiznot": OutFailed, "old ping": OutFailed,
		"tagged jplain1": OutPending, "notice jplain1": OutPending, "live reply": OutPending, "turn reply": OutPending,
	} {
		var state string
		if err := s.db.QueryRow(`SELECT state FROM outbound WHERE text=?`, text).Scan(&state); err != nil || state != want {
			t.Fatalf("%q: %q %v, want %s", text, state, err, want)
		}
	}
}

func TestLegacySecretaryUntaggedProtectsRepliesAndAmbiguousRows(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	owner := core.Principal{Platform: core.PlatformTelegram, ID: "42"}
	principal, _ := json.Marshal(owner)
	insertJob := func(id, kind, def string) {
		if _, err := s.db.Exec(`INSERT INTO jobs(id,name,kind,creator,principal,created_iface,created_chat,created_thread,created_private,def,state,created_at,updated_at) VALUES(?,?,?,?,?,'telegram','42','biz73',1,?,?,1,1)`, id, id, kind, owner.Key(), string(principal), def, JobActive); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO job_runs(job_id,version,slot,due_at,trigger,state,ended_at) VALUES(?,1,'old',4000,'schedule',?,5000)`, id, RunOK); err != nil {
			t.Fatal(err)
		}
	}
	// Case 1: notify job with multiple candidate rows in the 2s window + a !status reply (reply_to != '').
	insertJob("jbizn2", "notify", `{"kind":"notify","to":"slack:C1","text":"scheduled ping"}`)
	// Case 2: watch job with ambiguous multiple turnless rows in the 2s window (another chat).
	insertJob("jbizw2", "watch", `{"kind":"watch","to":"slack:C2","prompt":"check"}`)
	// Case 3: watch job with single matching untagged row (another chat).
	insertJob("jbizw1", "watch", `{"kind":"watch","to":"slack:C3","prompt":"check"}`)

	for _, r := range []struct {
		chat, replyTo, text string
	}{
		{"C1", "msg1", "status ok"},
		{"C1", "", "scheduled ping"},
		{"C1", "", "unrelated turnless"},
		{"C2", "", "watch alert a"},
		{"C2", "", "watch alert b"},
		{"C3", "", "single watch alert"},
	} {
		if _, err := s.db.Exec(`INSERT INTO outbound(iface,chat,thread,reply_to,text,extra,state,created_at) VALUES('slack',?,'',?,?,'',?,5002)`, r.chat, r.replyTo, r.text, OutPending); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := s.RecoverRuns(func(Interrupted) core.Outbound { return core.Outbound{} }, func(InboundRow) core.Outbound { return core.Outbound{} }); err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]string{
		"status ok":          OutPending,
		"scheduled ping":     OutFailed,
		"unrelated turnless": OutPending,
		"watch alert a":      OutPending,
		"watch alert b":      OutPending,
		"single watch alert": OutFailed,
	} {
		var state string
		if err := s.db.QueryRow(`SELECT state FROM outbound WHERE text=?`, text).Scan(&state); err != nil || state != want {
			t.Fatalf("%q: %q %v, want %s", text, state, err, want)
		}
	}
}

// Finding R3-2: an older version stored some Secretary rows with the
// biz<chat> in the chat column. They never count as the owner's private
// chat, control binding, control origin or ingress.
func TestLegacySecretaryChatNeverPrivateIngress(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	owner := core.Principal{Platform: core.PlatformTelegram, ID: "42"}
	dm := core.ConvKey{Interface: core.PlatformTelegram, Chat: "42"}
	biz := core.ConvKey{Interface: core.PlatformTelegram, Chat: "biz73"}
	for i, k := range []core.ConvKey{dm, biz} {
		if _, _, err := s.AddInbound(core.Inbound{Conv: k, MsgID: fmt.Sprint(i), From: owner, Origin: core.OriginLive, Text: "hi", Private: true}); err != nil {
			t.Fatal(err)
		}
	}
	if k, ok, err := s.PrivateChat(owner); err != nil || !ok || k != dm {
		t.Fatalf("private chat %+v %v %v, want the owner DM", k, ok, err)
	}
	if _, k, err := s.ControlBinding(owner.Key()); err != nil || k != dm {
		t.Fatalf("control binding %+v %v, want the owner DM", k, err)
	}
	if err := s.ControlOrigin(owner, biz, true); err == nil {
		t.Fatal("a secretary chat counted as a live control origin")
	}
	if err := s.OwnerIngress(biz, []string{owner.Key()}); err == nil {
		t.Fatal("a secretary chat counted as owner ingress")
	}
}
