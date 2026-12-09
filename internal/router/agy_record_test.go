package router

import (
	"strings"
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
