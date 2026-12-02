package router

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/fakeharness"
	"github.com/misunders2d/heimdall/internal/harness"
)

// shortLimit restarts e with a run time limit of a few seconds.
func shortLimit(e *env) {
	e.stop()
	stopOnce.Delete(e.st)
	e.opt.Harness.RunTimeoutSeconds = 2
	e.start()
}

// A job run its time limit stopped after it started is continued in the
// same native session; its reply is delivered once and the run is ok.
func TestJobTimeoutContinuesInItsSession(t *testing.T) {
	e := schedEnv(t, []string{"omp"}, "omp")
	shortLimit(e)
	id := e.addJob(`{"name":"digest","schedule":{"every":"1h"},"to":"tg:-100","prompt":"SLEEP digest"}`)
	want(t, e.ask(ownerDM, "!job run "+id), "Check queued")
	out := e.reply()
	if out.Conv != group {
		t.Fatalf("delivered %+v, want the job's target", out)
	}
	want(t, out, "resumed=true", "Your time limit was hit")
	e.noReply(time.Second) // no status line, failure notice or second copy
	inputs := fakeharness.Inputs(e.state)
	if len(inputs) != 2 || !strings.Contains(inputs[0].Text, "SLEEP digest") || !strings.HasPrefix(inputs[1].Text, overtimeInput) {
		t.Fatalf("inputs %+v", inputs)
	}
	if h := e.history(id); !strings.Contains(h, " ok") {
		t.Fatalf("history %q", h)
	}
}

// A run that hits the limit every time is continued OvertimeResumes times,
// then fails with a notice that says so.
func TestJobTimeoutContinuationsRunOut(t *testing.T) {
	e := schedEnv(t, []string{"omp"}, "omp")
	shortLimit(e)
	if err := os.WriteFile(filepath.Join(e.state, "sleep-always"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	id := e.addJob(`{"name":"digest","schedule":{"every":"1h"},"to":"tg:-100","prompt":"SLEEP digest"}`)
	want(t, e.ask(ownerDM, "!job run "+id), "Check queued")
	out := e.reply()
	if out.Conv != ownerDM {
		t.Fatalf("notice %+v, want the creator's chat", out)
	}
	want(t, out, "Scheduled task failed", "Cause: timeout again after it was continued 2 times from where it stopped", "Automatic retry: no")
	e.noReply(time.Second)
	if n := len(fakeharness.Inputs(e.state)); n != 1+harness.OvertimeResumes {
		t.Fatalf("%d inputs, want %d", n, 1+harness.OvertimeResumes)
	}
	if h := e.history(id); !strings.Contains(h, "failed") {
		t.Fatalf("history %q", h)
	}
}

// A chat turn is continued too, with one status line, and its session stays
// resumable after the continuation finished cleanly.
func TestChatTimeoutContinues(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"claude"}, "claude")
	shortLimit(e)
	e.send(owner, "c1", "SLEEP report")
	want(t, e.reply(), overtimeLine)
	out := e.reply()
	want(t, out, "resumed=true", "Your time limit was hit")
	if strings.Contains(out.Text, "too long") {
		t.Fatal(out.Text)
	}
	e.noReply(500 * time.Millisecond)
	e.send(owner, "c1", "next")
	want(t, e.reply(), "resumed=true", `last="next"`)
}

// A chat turn that keeps hitting the limit ends with the plain notice.
func TestChatTimeoutContinuationsRunOut(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"claude"}, "claude")
	shortLimit(e)
	if err := os.WriteFile(filepath.Join(e.state, "sleep-always"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.send(owner, "c1", "SLEEP report")
	want(t, e.reply(), overtimeLine)
	want(t, e.reply(), "hit its time limit again after it was continued 2 times", "starts fresh")
	e.noReply(500 * time.Millisecond)
	if n := len(fakeharness.Inputs(e.state)); n != 1+harness.OvertimeResumes {
		t.Fatalf("%d inputs, want %d", n, 1+harness.OvertimeResumes)
	}
}

// A stop is not a time limit: the turn is never continued.
func TestStoppedTurnIsNotContinued(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"claude"}, "claude")
	e.send(owner, "c1", "SLEEP report")
	e.waitInputs(1)
	e.send(owner, "c1", "!stop")
	want(t, e.reply(), "Stopping")
	e.noReply(time.Second)
	if n := len(fakeharness.Inputs(e.state)); n != 1 {
		t.Fatalf("%d inputs, want 1", n)
	}
}
