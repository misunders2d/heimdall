package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/store"
)

// Unreadable access files (mid-rewrite) admit nobody but are no denial: a
// due run stays pending on the same (job, slot) row, no attempt spent, and
// starts once the files read again. A real denial still pauses the job.
func TestAccessUnavailableKeepsRunPending(t *testing.T) {
	r := newRig(t)
	id := r.add(asBoss, `{"name":"a","schedule":{"every":"1h"},"prompt":"p"}`)
	dir := t.TempDir() // no access files yet: unreadable
	r.s.access = core.Access{Dir: dir, Mode: core.ModeCorporate}
	r.now = r.now.Add(time.Hour)
	r.tick()
	runs := r.runs(id)
	if len(r.rows) != 0 || len(runs) != 1 || runs[0].State != store.RunPending || runs[0].Attempt != 0 || !runs[0].NotBefore.IsZero() && runs[0].NotBefore.After(r.now) {
		t.Fatalf("run while access files unreadable: rows %d runs %+v", len(r.rows), runs)
	}
	if j, _, _ := r.st.Job(id); j.State != store.JobActive {
		t.Fatalf("job paused while access files unreadable: %+v", j)
	}
	// Readable again, the creator not admitted: a real denial pauses.
	for name, data := range map[string]string{"whitelist.json": `{}`, "blacklist.json": `{}`, "admins.json": `{}`, "identities.json": `{}`, "capabilities.json": `{}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r.tick()
	if j, _, _ := r.st.Job(id); j.State != store.JobPaused {
		t.Fatalf("denied creator's job not paused: %+v runs %+v", j, r.runs(id))
	}
}

// The same at turn start (Admit): unreadable access files are no denial.
// The run goes back to pending as the same attempt, with no notice and no
// failure counted, however often it happens (more than pause_after and
// every retry backoff), and runs once the files read again.
func TestAdmitAccessUnavailableWaits(t *testing.T) {
	r := newRig(t)
	id := r.add(asBoss, `{"name":"a","schedule":{"every":"1h"},"prompt":"p"}`)
	good := r.s.access
	r.now = r.now.Add(time.Hour)
	for i := 0; i < 6; i++ {
		r.s.access = good
		r.tick()
		if len(r.rows) != i+1 {
			t.Fatalf("pass %d: run not handed over (%d rows) %+v", i, len(r.rows), r.runs(id))
		}
		row := r.rows[i]
		turn, ok := r.s.Begin(row)
		if !ok {
			t.Fatalf("pass %d: run may not begin", i)
		}
		tid, err := r.st.StartTurn(row.Conv, core.RoleOwner, row.From.Key(), "", []int64{row.ID}, "")
		if err != nil {
			t.Fatal(err)
		}
		r.s.access = core.Access{Dir: t.TempDir(), Mode: core.ModeCorporate}
		_, err = r.s.Admit(context.Background(), turn)
		if !errors.Is(err, core.ErrAccessUnavailable) {
			t.Fatalf("admit with unreadable access files: %v", err)
		}
		e := r.s.End(Outcome{Turn: turn, Identity: err})
		if _, err := r.st.EndTurn(tid, 1, row.Conv, row.From.Key(), e); err != nil {
			t.Fatal(err)
		}
		runs, j := r.runs(id), r.job(id)
		if len(e.Notices) != 0 || e.Reply != nil || len(runs) != 1 || runs[0].State != store.RunPending || runs[0].Attempt != 0 || j.State != store.JobActive || j.Fails != 0 {
			t.Fatalf("pass %d: %+v; runs %+v; job %s fails %d", i, e, runs, j.State, j.Fails)
		}
		if out := r.sent(); len(out) != 0 {
			t.Fatalf("pass %d: notices %s", i, texts(out))
		}
		r.now = r.now.Add(2 * time.Second)
	}
	r.s.access = good
	r.tick()
	r.finish("all good", Outcome{Harness: "pi"})
	if runs := r.runs(id); runs[0].State != store.RunOK || runs[0].Attempt != 0 {
		t.Fatalf("run after access returned: %+v", runs)
	}
	if out := r.sent(); len(out) != 1 || out[0].Text != "all good" {
		t.Fatalf("delivered %s", texts(out))
	}
	// A real denial at turn start still refuses the run and pauses the job.
	r.now = r.now.Add(time.Hour)
	r.tick()
	turn, ok := r.s.Begin(r.rows[len(r.rows)-1])
	if !ok {
		t.Fatal("not begun")
	}
	r.s.access = core.Access{Mode: core.ModeCorporate, Owners: map[string]bool{}}
	_, err := r.s.Admit(context.Background(), turn)
	if e := r.s.End(Outcome{Turn: turn, Identity: err}); err == nil || errors.Is(err, ErrTemporary) || e.Run.JobState != store.JobPaused {
		t.Fatalf("denied creator: %v %+v", err, e.Run)
	}
}

// A notify run waits on Slack re-verification; a pause or edit committed
// meanwhile wins: the old text is never enqueued (the job's state and
// version are checked in the transaction that enqueues it). An edited job
// sends its new text on the next pass.
func TestNotifyFencedByChangeDuringVerification(t *testing.T) {
	for _, change := range []string{"pause", "edit"} {
		t.Run(change, func(t *testing.T) {
			r := newRig(t)
			r.s.cfg.Interfaces = append(r.s.cfg.Interfaces, core.PlatformSlack)
			slackBoss := core.SlackPrincipal("boss@example.com", "T1", "boss")
			r.s.access.Owners[slackBoss.Key()] = true
			as := Caller{Principal: slackBoss, Role: core.RoleOwner, Conv: core.ConvKey{Interface: core.PlatformSlack, Chat: "D1"}, Private: true}
			var id string
			once := true
			r.s.Reverify = func(_ context.Context, p core.Principal) (Verified, bool, error) {
				if once { // the owner acts while Slack answers
					once = false
					if change == "pause" {
						r.cmd(as, "job pause "+id)
					} else {
						r.cmd(as, `job edit `+id+` {"text":"pong"}`)
						if j, _, _ := r.st.Job(id); j.State != store.JobActive {
							// an owner edit applies at once in a private chat
							t.Fatalf("edit not applied: %+v", j)
						}
					}
				}
				return Verified{Principal: p, OAuthActor: "sl_user_U1"}, true, nil
			}
			id = r.add(as, `{"name":"n","kind":"notify","schedule":{"every":"1h"},"text":"ping"}`)
			r.now = r.now.Add(time.Hour)
			r.tick()
			if out := slackSent(r); len(out) != 0 {
				t.Fatalf("stale notify text enqueued after %s: %+v", change, out)
			}
			r.tick()
			out := slackSent(r)
			switch change {
			case "pause":
				if len(out) != 0 || r.runs(id)[0].State != store.RunCancelled {
					t.Fatalf("paused job's run: %+v %+v", out, r.runs(id))
				}
			case "edit":
				if len(out) != 1 || out[0].Text != "pong" {
					t.Fatalf("edited job's run: %+v %+v", out, r.runs(id))
				}
			}
		})
	}
}
