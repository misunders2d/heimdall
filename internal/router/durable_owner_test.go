package router

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/durable"
	"github.com/misunders2d/heimdall/internal/fakeharness"
)

// Owner turns are told of all other live work: in the owner's private chat
// each item, in a shared chat only counts by kind, state and engine. Never
// message text; employees are told nothing.
func TestOwnerTurnsSeeLiveWork(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp"}, "omp")
	e.send(employee, "c1", "secret task WAIT_STEER")
	e.waitReadyOn("c1", "omp")
	ownerP := core.Principal{Platform: "fake", ID: "owner", Name: "owner"}
	prompt := func(marker string) string {
		for _, in := range fakeharness.Inputs(e.state) {
			if strings.Contains(in.Text, marker) {
				return in.Text + "\n" + in.Context
			}
		}
		t.Fatalf("no input with %q", marker)
		return ""
	}
	e.f.in <- core.Inbound{Conv: core.ConvKey{Interface: "fake", Chat: "c2"}, MsgID: "p1", From: ownerP, Origin: core.OriginLive, Text: "private hello", Private: true}
	e.reply()
	private := prompt("private hello")
	if !strings.Contains(private, "other live work right now") || !strings.Contains(private, "- chat turn in fake/c1 (employee), running on omp, since ") || strings.Contains(private, "secret task") {
		t.Fatalf("private prompt:\n%s", private)
	}
	e.send(owner, "c3", "shared hello")
	e.reply()
	shared := prompt("shared hello")
	if !strings.Contains(shared, "other live work right now") || !strings.Contains(shared, "1 chat turn running on omp") || strings.Contains(shared, "fake/c1") {
		t.Fatalf("shared prompt:\n%s", shared)
	}
	e.send(employee, "c4", "employee hello")
	e.reply()
	if p := prompt("employee hello"); strings.Contains(p, "live work") {
		t.Fatalf("employee prompt:\n%s", p)
	}
	e.send(employee, "c1", "FINISH")
	e.reply()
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
// continuation carries the caller's frame as its turn context, as a first
// attempt does (a hook without staged context blocks the prompt).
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
	if last.Harness != "claude" || !last.HookContext || !strings.Contains(last.Context, "[Heimdall | from") || !strings.Contains(last.Text, "Heimdall continues this request") {
		t.Fatalf("continued Claude input %+v", last)
	}
}

// Open durable tasks are part of live work: listed in the owner's private
// chat, counted in a shared chat.
func TestOwnerTurnsSeeOpenTasks(t *testing.T) {
	e, rt := workEnv(t)
	ownerP := core.Principal{Platform: "fake", ID: "owner", Name: "owner"}
	if _, err := rt.Admit(durable.Commitment{Issue: "MEL-9", Title: "Confirm the supplier PO", Brief: "synthetic", Owner: ownerP, Creator: ownerP.Key(), Route: core.ConvKey{Interface: "fake", Chat: "c2"}, Resource: "default"}); err != nil {
		t.Fatal(err)
	}
	seen := func(marker string) string {
		for _, in := range fakeharness.Inputs(e.state) {
			if strings.Contains(in.Text, marker) {
				return in.Text + "\n" + in.Context
			}
		}
		t.Fatalf("no input with %q", marker)
		return ""
	}
	e.f.in <- core.Inbound{Conv: core.ConvKey{Interface: "fake", Chat: "c2"}, MsgID: "p1", From: ownerP, Origin: core.OriginLive, Text: "private hello", Private: true}
	e.reply()
	if p := seen("private hello"); !strings.Contains(p, `- task MEL-9 "Confirm the supplier PO", `) {
		t.Fatalf("private prompt:\n%s", p)
	}
	e.send(owner, "c3", "shared hello")
	e.reply()
	if p := seen("shared hello"); !strings.Contains(p, "1 task ") || strings.Contains(p, "MEL-9") {
		t.Fatalf("shared prompt:\n%s", p)
	}
}
