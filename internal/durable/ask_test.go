package durable

import (
	"strings"
	"testing"
)

// The text after !work retry ISSUE reaches the next wake word for word,
// line breaks and spacing included.
func TestRetryTextReachesNextWake(t *testing.T) {
	fastWakes(t)
	a := &planAssistant{plan: map[string]WorkResult{
		"MEL-500/1/work/1": {Turn: 1, Held: "the harness asked for a native approval", Class: WakeApproval},
		"MEL-500/1/work/2": {Turn: 2, Report: "done"},
	}}
	e := open(t, t.TempDir(), Options{Assistant: a, Silence: -1})
	defer e.close()
	e.cmd("add MEL-500 Order the labels")
	e.held("MEL-500", "approval")
	if got := e.cmdAs("r1", "work retry  mel-500  Use the  blue ones,\nnot retry MEL-500 red."); got != "Sent retry to MEL-500." {
		t.Fatal(got)
	}
	e.phase("MEL-500", PhaseReported, 1)
	if p := a.prompt("MEL-500/1/work/2"); !strings.Contains(p, "Use the  blue ones,\nnot retry MEL-500 red.") {
		t.Fatalf("retry text never reached the next wake:\n%s", p)
	}
}
