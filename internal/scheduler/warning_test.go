package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/harness"
	"github.com/misunders2d/heimdall/internal/store"
)

// A scheduled run's delivery note (here: not continued because AGY keeps
// no readable record) reaches the creator's private failure notice after
// a failure, a timeout and a restart; the fixed cause stays the category.
func TestSchedFailureNoticeCarriesWarning(t *testing.T) {
	const note = "not continued: agy keeps no record Heimdall can read, so its tool calls could repeat; check what it already did before resending"
	for name, c := range map[string]struct {
		res   harness.Result
		cause string
	}{
		"failure": {harness.Result{Failure: "Antigravity ended before its request settled", Warning: note}, "harness error"},
		"timeout": {harness.Result{Cancelled: true, Cause: harness.CauseTimeout, Warning: note}, "timeout"},
		"restart": {harness.Result{Failure: "interrupted by a restart", Warning: note}, "harness error"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			id := r.add(asBoss, `{"name":"agyjob","tz":"UTC","schedule":{"every":"1h"},"prompt":"p"}`)
			r.now = r.now.Add(time.Hour)
			r.tick()
			r.sent()
			e := r.finish("", Outcome{Harness: "agy", Result: c.res})
			outs := r.sent()
			if e.Run.State != store.RunFailed || len(outs) == 0 {
				t.Fatalf("end %+v notices %+v", e, outs)
			}
			if body := outs[0].Text; !strings.Contains(body, "Cause: "+c.cause) || !strings.Contains(body, note) {
				t.Fatalf("notice: %s", body)
			}
			if runs := r.runs(id); !strings.Contains(runs[0].Cause, note) {
				t.Fatalf("run cause %q", runs[0].Cause)
			}
		})
	}
}
