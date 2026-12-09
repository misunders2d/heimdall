package router

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/fakeharness"
)

// AGY keeps no native record Heimdall can read: a durable owner run cut
// off after AGY took it (a tool completed, then AGY exited before its
// reply) stops for review, never re-runs the request on another engine
// blind to what was done.
func TestAgyDurableNoRecordStopsForReview(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"agy", "omp"}, "agy", "omp")
	e.send(owner, "c1", "x TOOL TOOLEXIT")
	out := e.reply()
	want(t, out, "agy could not finish this")
	want(t, out, "not continued: agy keeps no record Heimdall can read")
	for _, in := range fakeharness.Inputs(e.state) {
		if in.Harness != "agy" || strings.Contains(in.Text, "Heimdall continues this request") {
			t.Fatalf("request re-run after AGY took it: %+v", in)
		}
	}
	e.noReply(300 * time.Millisecond)
}

// A restart that cut an AGY attempt stops the run for review the same way.
func TestAgyRestartNoRecordStopsForReview(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"agy", "omp"}, "agy", "omp")
	e.send(owner, "c1", "x HANGPRE=agy")
	e.waitFile("hang-pre")
	e.stop()
	stopOnce.Delete(e.st)
	e.start()
	out := e.reply()
	want(t, out, "not continued: agy keeps no record Heimdall can read")
	for _, in := range fakeharness.Inputs(e.state) {
		if in.Harness != "agy" {
			t.Fatalf("request re-run after a restart cut AGY: %+v", in)
		}
	}
}

// filesBoom panics once in the runner's outbox collection when armed: a
// Heimdall bug after the engine took the request.
type filesBoom struct {
	*fakeIface
	armed atomic.Bool
}

func (b *filesBoom) SendsFiles() bool {
	if b.armed.CompareAndSwap(true, false) {
		panic("files")
	}
	return b.fakeIface.SendsFiles()
}

// A runner panic after AGY took the prompt carries AGY into the panic's
// end: the run stops for review, never continued blind.
func TestAgyDurablePanicAfterPromptStopsForReview(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"agy", "omp"}, "agy", "omp")
	e.stop()
	stopOnce.Delete(e.st)
	var b *filesBoom
	e.wrap = func(f *fakeIface) Interface { b = &filesBoom{fakeIface: f}; return b }
	e.start()
	b.files.Store(true) // the turn gets an outbox, collected after the answer
	e.send(owner, "c1", "x SLOW")
	e.waitReadyOn("c1", "agy")
	b.armed.Store(true)
	out := e.reply()
	want(t, out, "Something went wrong in Heimdall", "not continued: agy keeps no record Heimdall can read", "— heimdall")
	for _, in := range fakeharness.Inputs(e.state) {
		if in.Harness != "agy" || strings.Contains(in.Text, "Heimdall continues this request") {
			t.Fatalf("request re-run after AGY took it: %+v", in)
		}
	}
	e.noReply(300 * time.Millisecond)
}

// A limit during AGY's protocol start (no prompt ever written) is no
// reason to stop for review: the run continues and finishes.
func TestAgyDurableTimeoutBeforePromptContinues(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"agy"}, "agy")
	e.stop()
	stopOnce.Delete(e.st)
	e.opt.Harness.RunTimeoutSeconds = 1
	e.start()
	if err := os.WriteFile(filepath.Join(e.state, "agy-hang-init"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.send(owner, "c1", "hello")
	out := e.reply()
	if strings.Contains(out.Text, "took too long") || strings.Contains(out.Text, "not continued") {
		t.Fatalf("reply = %+v", out)
	}
	if ins := fakeharness.Inputs(e.state); len(ins) != 1 || ins[0].Harness != "agy" {
		t.Fatalf("inputs %+v", ins)
	}
	e.noReply(300 * time.Millisecond)
}

// The same on a later message whose AGY conversation is resumed cold (no
// warm process): the continuation carries the request itself, since the
// conversation never got it.
func TestAgyDurableTimeoutBeforePromptOnResumeKeepsRequest(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"agy"}, "agy")
	e.stop()
	stopOnce.Delete(e.st)
	e.opt.Harness.RunTimeoutSeconds = 1
	e.opt.Harness.MaxWarmPerHarness = map[string]int{"agy": 0}
	e.start()
	e.send(owner, "c1", "first ask")
	want(t, e.reply(), "first ask")
	if err := os.WriteFile(filepath.Join(e.state, "agy-hang-init"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.send(owner, "c1", "second ask")
	out := e.reply()
	if strings.Contains(out.Text, "took too long") || strings.Contains(out.Text, "not continued") {
		t.Fatalf("reply = %+v", out)
	}
	ins := fakeharness.Inputs(e.state)
	if len(ins) != 2 || !strings.Contains(ins[1].Text, "second ask") || !strings.Contains(ins[1].Text, "Heimdall continues this request") {
		t.Fatalf("inputs %+v", ins)
	}
	e.noReply(300 * time.Millisecond)
}
