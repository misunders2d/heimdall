package harness

import (
	"context"
	"os"
	"strings"
	"testing"
)

type unknownSteerBridge struct{ stubBridge }

func (unknownSteerBridge) steer(context.Context, string, string, []Image) SteerOutcome {
	return SteerUnknown
}

// A steer whose acceptance is unknown must not leave its staged handover
// behind: a later steer with the same text (a bare "yes") would otherwise
// take that older, stale context (the hook takes the oldest match first).
func TestUnknownSteerHandoverFenced(t *testing.T) {
	dir := t.TempDir()
	r := &Run{bridge: &unknownSteerBridge{}, contextDir: dir, harness: "pi", done: make(chan struct{}), exited: make(chan struct{})}
	if got := r.SteerContext(context.Background(), "s1", "yes", nil, "stale frame"); got != SteerUnknown {
		t.Fatalf("steer outcome %s", got)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			t.Fatalf("handover of an unknown steer left staged: %s", e.Name())
		}
	}
}
