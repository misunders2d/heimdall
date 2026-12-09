package router

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/durable"
	"github.com/misunders2d/heimdall/internal/fakeharness"
	"github.com/misunders2d/heimdall/internal/harness"
	"github.com/misunders2d/heimdall/internal/store"
)

// Owner turns are told of every job run: by name in the owner's private
// chat, as counts in a shared chat. Never message text; employees are told
// nothing.
// OMP and AGY have no turn-context channel: the note is in their prompt,
// never dropped; their static rules are launch instructions, not prompt.
func TestOwnerTurnsSeeLiveWork(t *testing.T) {
	for _, h := range []string{"omp", "agy"} {
		t.Run(h, func(t *testing.T) { ownerTurnsSeeLiveWork(t, h) })
	}
}

func ownerTurnsSeeLiveWork(t *testing.T, h string) {
	// The job itself runs on OMP (the fake AGY cannot stay busy).
	e := schedEnv(t, []string{h, "omp"}, h, "omp")
	id := e.addJob(`{"name":"nightly-x","schedule":{"every":"1h"},"harness":"omp","prompt":"SLEEP secret task"}`)
	e.ask(ownerDM, "!job run "+id)
	eventuallyTrue(t, "job running", func() bool {
		jobs, _ := e.st.LiveJobs()
		return len(jobs) == 1 && jobs[0].Running
	})
	prompt := func(marker string) string {
		for _, in := range fakeharness.Inputs(e.state) {
			if strings.Contains(in.Text, marker) {
				return in.Text
			}
		}
		t.Fatalf("no input with %q", marker)
		return ""
	}
	e.ask(ownerDM, "private hello")
	if p := prompt("private hello"); !strings.Contains(p, "other live work") || !strings.Contains(p, `Job runs: "nightly-x" running.`) || strings.Contains(p, "secret task") {
		t.Fatalf("private prompt:\n%s", p)
	} else if strings.Contains(p, "heimdall-job") {
		t.Fatalf("%s prompt carries the static rules:\n%s", h, p)
	}
	for _, in := range fakeharness.Inputs(e.state) {
		if strings.Contains(in.Text, "private hello") && !strings.Contains(in.Instructions, "heimdall-job") {
			t.Fatalf("%s: static rules not in the launch instructions: %q", h, in.Instructions)
		}
	}
	e.ask(group, "@bot shared hello")
	if p := prompt("shared hello"); !strings.Contains(p, "Job runs: 1 running, 0 waiting.") || strings.Contains(p, "nightly-x") {
		t.Fatalf("shared prompt:\n%s", p)
	}
	e.sendIn(core.Principal{Platform: "fake", ID: "employee", Name: "employee"}, core.ConvKey{Interface: "telegram", Chat: "5"}, "employee hello")
	e.reply()
	if p := prompt("employee hello"); strings.Contains(p, "live work") {
		t.Fatalf("employee prompt:\n%s", p)
	}
	want(t, e.ask(ownerDM, "!job stop "+id), "Stopping")
}

// A stop whose fence cannot be recorded fails: the turn keeps running (a
// crash could otherwise continue a run its owner stopped), the caller is
// told, and a later stop that records succeeds.
func TestStopFailsWhenItsFenceCannotBeRecorded(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp"}, "omp")
	e.send(owner, "a", "long WAIT_STEER")
	e.waitReadyOn("a", "omp")
	db, err := sql.Open("sqlite", "file:"+e.dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER block_fence BEFORE UPDATE OF no_resume ON turns BEGIN SELECT RAISE(ABORT,'synthetic fence failure'); END`); err != nil {
		t.Fatal(err)
	}
	e.send(owner, "a", "!stop")
	want(t, e.reply(), "Stop could not be recorded")
	e.send(owner, "a", "!status")
	if out := e.reply(); strings.Contains(out.Text, "Running: nothing") {
		t.Fatalf("turn stopped without its fence: %s", out.Text)
	}
	if _, err := db.Exec(`DROP TRIGGER block_fence`); err != nil {
		t.Fatal(err)
	}
	e.send(owner, "a", "!stop")
	want(t, e.reply(), "Stopping current run.")
	e.noReply(300 * time.Millisecond)
}

// A continued attempt on Claude passes Heimdall's real input hook: the
// native prompt is the original request; the continuation header and the
// caller's frame are its turn context (a hook without staged context blocks
// the prompt).
func TestOwnerContinuationOnClaudeHasHookContext(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp", "claude"}, "omp", "claude")
	e.stop()
	stopOnce.Delete(e.st)
	e.opt.Accounts = hookedAccounts{e.opt.Accounts}
	e.start()
	e.send(owner, "c1", "x STREAMERR=omp")
	want(t, e.reply(), "claude#1")
	in := fakeharness.Inputs(e.state)
	last := in[len(in)-1]
	if last.Harness != "claude" || !last.HookContext || !strings.Contains(last.Context, "[Heimdall | from") || !strings.Contains(last.Context, "Heimdall continues this request") || last.Text != "x STREAMERR=omp" {
		t.Fatalf("continued Claude input %+v", last)
	}
}

// The owner's tasks are part of live work in the owner's private chat, as
// a count and their issues (task_list / !work list has the rest); a shared
// chat gets no task lines.
func TestOwnerTurnsSeeOpenTasks(t *testing.T) {
	e, rt := workEnv(t)
	ownerP := core.Principal{Platform: "fake", ID: "owner", Name: "owner"}
	seen := func(marker string) string {
		for _, in := range fakeharness.Inputs(e.state) {
			if strings.Contains(in.Text, marker) {
				return in.Text + "\n" + in.Context
			}
		}
		t.Fatalf("no input with %q", marker)
		return ""
	}
	e.f.in <- core.Inbound{Conv: core.ConvKey{Interface: "fake", Chat: "c2"}, MsgID: "p0", From: ownerP, Origin: core.OriginLive, Text: "nothing yet", Private: true}
	e.reply()
	if p := seen("nothing yet"); strings.Contains(p, "live work") || strings.Contains(p, "No tracked") {
		t.Fatalf("empty task list leaked:\n%s", p)
	}
	if _, err := rt.Admit(durable.Commitment{Issue: "MEL-9", Title: "Confirm the supplier PO", Brief: "synthetic", Owner: ownerP, Creator: ownerP.Key(), Route: core.ConvKey{Interface: "fake", Chat: "c2"}, Resource: "default"}); err != nil {
		t.Fatal(err)
	}
	e.f.in <- core.Inbound{Conv: core.ConvKey{Interface: "fake", Chat: "c2"}, MsgID: "p1", From: ownerP, Origin: core.OriginLive, Text: "private hello", Private: true}
	e.reply()
	if p := seen("private hello"); !strings.Contains(p, "Tasks (1): MEL-9; details via task_list or !work list.") || strings.Contains(p, "supplier PO") {
		t.Fatalf("private prompt:\n%s", p)
	}
	e.send(owner, "c3", "shared hello")
	e.reply()
	if p := seen("shared hello"); strings.Contains(p, "MEL-9") {
		t.Fatalf("shared prompt:\n%s", p)
	}
}

// An engine failure after an accepted steer: the next engine gets the steer
// again from the stored messages, with its image.
func TestOwnerContinuationCarriesSteerImages(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp", "pi"}, "omp", "pi")
	e.send(owner, "c1", "x WAIT_STEER STEERFAIL=omp")
	e.waitReadyOn("c1", "omp")
	p := filepath.Join(e.uploads, "s1")
	if err := os.WriteFile(p, []byte("\x89PNG fake"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.f.in <- core.Inbound{Conv: core.ConvKey{Interface: "fake", Chat: "c1"}, MsgID: "s1", From: core.Principal{Platform: "fake", ID: "owner", Name: "owner"}, Origin: core.OriginLive, Text: "look FINISH", Attachments: []core.Attachment{{Kind: "photo", Name: "photo.png", MIME: "image/png", Size: 10, Source: "message", Stored: p}}}
	want(t, e.reply(), "pi#1")
	in := fakeharness.Inputs(e.state)
	last := in[len(in)-1]
	if last.Harness != "pi" || last.Images != 1 || !strings.Contains(last.Context, "Steer accepted during the request") || last.Text != "x WAIT_STEER STEERFAIL=omp\n\nlook FINISH" {
		t.Fatalf("next engine input %+v", last)
	}
}

// A job pause committed while a cut-off run waits to try again: nothing
// launches, and the run ends once, cancelled, with no further line.
func TestOwnerJobPausedDuringBackoffLaunchesNothing(t *testing.T) {
	e := schedEnv(t, []string{"omp"}, "omp")
	e.stop()
	stopOnce.Delete(e.st)
	e.opt.Harness.RunTimeoutSeconds = 1
	e.tune = func(r *Router) { r.contBackoff = 3 * time.Second }
	e.start()
	id := e.addJob(`{"name":"slow","schedule":{"every":"1h"},"prompt":"SLEEP"}`)
	e.ask(ownerDM, "!job run "+id)
	db, err := sql.Open("sqlite", "file:"+e.dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	eventuallyTrue(t, "second attempt waiting", func() bool {
		var attempt int
		return db.QueryRow(`SELECT attempt FROM turns WHERE chat=?`, core.SchedChat(id)).Scan(&attempt) == nil && attempt == 2
	})
	want(t, e.ask(ownerDM, "!job pause "+id), "Paused")
	eventuallyTrue(t, "run settled", func() bool {
		var state string
		return db.QueryRow(`SELECT state FROM job_runs WHERE job_id=?`, id).Scan(&state) == nil && state == store.RunCancelled
	})
	var state, cause string
	var noResume int
	if err := db.QueryRow(`SELECT t.state,t.no_resume,r.cause FROM turns t, job_runs r WHERE t.chat=? AND r.job_id=?`, core.SchedChat(id), id).Scan(&state, &noResume, &cause); err != nil || state != store.TurnCancelled || noResume != 1 || cause != "job paused: not continued" {
		t.Fatalf("turn %s fenced %d run cause %q %v", state, noResume, cause, err)
	}
	if n := len(fakeharness.Inputs(e.state)); n != 1 {
		t.Fatalf("launches %d", n)
	}
	e.noReply(500 * time.Millisecond)
}

// A stop recorded while the run waits to try again beats the queued
// attempt and any give-up: the stop's one line, nothing more launches.
func TestOwnerStopDuringBackoffBeatsContinuation(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp"}, "omp")
	e.stop()
	stopOnce.Delete(e.st)
	e.opt.Harness.RunTimeoutSeconds = 1
	e.tune = func(r *Router) { r.contBackoff = 3 * time.Second }
	e.start()
	e.send(owner, "c1", "SLEEP")
	db, err := sql.Open("sqlite", "file:"+e.dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	eventuallyTrue(t, "second attempt waiting", func() bool {
		var attempt int
		return db.QueryRow(`SELECT attempt FROM turns WHERE chat='c1'`).Scan(&attempt) == nil && attempt == 2
	})
	e.send(owner, "c1", "!stop")
	want(t, e.reply(), "Stopping current run")
	e.noReply(4 * time.Second)
	var state string
	var noResume int
	if err := db.QueryRow(`SELECT state,no_resume FROM turns WHERE chat='c1'`).Scan(&state, &noResume); err != nil || state != store.TurnCancelled || noResume != 1 {
		t.Fatalf("turn %s fenced %d %v", state, noResume, err)
	}
	if n := len(fakeharness.Inputs(e.state)); n != 1 {
		t.Fatalf("launches %d", n)
	}
}

// With every engine down the run waits between passes at a stored time that
// a restart keeps (not counted again), then finishes once an engine is back.
func TestOwnerAllEnginesDownWaitSurvivesRestart(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp", "pi"}, "omp", "pi")
	e.stop()
	stopOnce.Delete(e.st)
	e.tune = func(r *Router) { r.contBackoff = 3 * time.Second }
	down := filepath.Join(e.state, "down")
	if err := os.WriteFile(down, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.start()
	e.send(owner, "c1", "x DOWN")
	db, err := sql.Open("sqlite", "file:"+e.dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var retry int64
	var attempt int
	row := func() (int64, int, int, string) {
		var r int64
		var a, n int
		var failed string
		_ = db.QueryRow(`SELECT retry_at,attempt,restart_count,failed_harnesses FROM turns WHERE chat='c1'`).Scan(&r, &a, &n, &failed)
		return r, a, n, failed
	}
	eventuallyTrue(t, "pass spent", func() bool {
		r, a, n, failed := row()
		retry, attempt = r, a
		return r > 0 && n == 1 && failed == ""
	})
	e.stop()
	stopOnce.Delete(e.st)
	e.start()
	eventuallyTrue(t, "claimed again", func() bool {
		_, a, _, _ := row()
		return a > attempt
	})
	if r, _, n, _ := row(); r != retry || n != 1 {
		t.Fatalf("restart changed the wait: retry %d (was %d), count %d", r, retry, n)
	}
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	want(t, e.reply(), "omp#")
	e.noReply(300 * time.Millisecond)
}

// A cutoff that arrives while a steer is being handed over waits for the
// steer; a stop meanwhile stops the run, fenced, so finish starts no other
// attempt.
func TestOwnerStopWhileCutoffWaitsForSteer(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp"}, "omp")
	e.cancel()
	<-e.done
	stopOnce.Store(e.st, true)
	t.Cleanup(func() { e.st.Close() })
	k := core.ConvKey{Interface: "fake", Chat: "c1"}
	from := core.Principal{Platform: "fake", ID: "owner"}
	row, _, err := e.st.AddInbound(core.Inbound{Conv: k, From: from, MsgID: "m1", Origin: core.OriginLive, Text: "work"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := e.st.StartTurn(k, core.RoleOwner, owner, "m1", []int64{row.ID}, "")
	if err != nil {
		t.Fatal(err)
	}
	tr := &turn{id: id, attempt: 1, role: core.RoleOwner, from: from, who: owner, durable: true, steering: true, started: time.Now(), batch: []item{{row: row}}}
	tr.done = &doneEvent{t: tr, harness: "omp", res: harness.Result{Failure: "engine exited"}}
	c := &conv{r: e.r, key: k, turn: tr}
	if why, _ := c.next(tr, tr.done); why == "" {
		t.Fatal("the cutoff would not continue: no case to test")
	}
	if text := c.stop(core.RoleOwner, owner); text != "Stopping current run." {
		t.Fatalf("stop answered %q", text)
	}
	if why, _ := c.next(tr, tr.done); why != "" {
		t.Fatalf("stopped run continues (%s)", why)
	}
	db, err := sql.Open("sqlite", "file:"+e.dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var noResume int
	if err := db.QueryRow(`SELECT no_resume FROM turns WHERE id=?`, id).Scan(&noResume); err != nil || noResume != 1 {
		t.Fatalf("stop not fenced: %d %v", noResume, err)
	}
}
