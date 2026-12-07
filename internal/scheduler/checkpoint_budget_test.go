package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/harness"
	"github.com/misunders2d/heimdall/internal/store"
)

// A checkpoint answer longer than the harness keeps (harness.MaxAnswer) is
// cut before it reaches the scheduler and can never commit, so the scan
// would fail on every run. The run's note states the cap and asks for a
// partial scan (cause overflow) instead; the scheduler's own bound is the
// same cap.
func TestCheckpointBudgetFitsHarnessCap(t *testing.T) {
	r := newRig(t)
	id := r.add(asBoss, `{"name":"monitor","schedule":{"every":"30m"},"harness":"codex","prompt":"synthetic","quiet":true,"checkpoint":true}`)
	r.run(id)
	turn, ok := r.s.Begin(r.rows[0])
	if !ok {
		t.Fatal("begin failed")
	}
	if note := strings.Join(turn.Notes, "\n"); !strings.Contains(note, fmt.Sprintf("%d KiB", harness.MaxAnswer>>10)) {
		t.Fatalf("checkpoint note does not state the answer cap: %q", note)
	}
	var alerts []store.Alert
	for i := 0; len(alerts)*3800 <= harness.MaxAnswer+8000; i++ {
		alerts = append(alerts, store.Alert{Key: fmt.Sprintf("item-%d", i), Revision: "r1", Text: strings.Repeat("x", 3800)})
	}
	answer := checkpointAnswer(0, true, r.now.UTC().Format(time.RFC3339Nano), alerts)
	if len(answer) <= harness.MaxAnswer {
		t.Fatalf("fixture too small: %d", len(answer))
	}
	e := r.finish(answer, Outcome{Harness: "codex"})
	if e.Run.State != store.RunFailed || !strings.Contains(e.Run.Cause+fmt.Sprint(r.sent()), "overflow") {
		t.Fatalf("over-cap checkpoint: %+v", e.Run)
	}
}
