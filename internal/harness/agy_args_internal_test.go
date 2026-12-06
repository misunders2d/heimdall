package harness

import (
	"slices"
	"testing"
)

// agy 1.5.25 takes the word after -p as its prompt and never starts the
// stream-json turn (checked live 2026-12-06); AgentNet 28fe4fc8 launches
// stream-json without -p.
func TestAgyLaunchHasNoPrintFlag(t *testing.T) {
	args := defs["agy"].args
	if slices.Contains(args, "-p") || slices.Contains(args, "--print") || !slices.Contains(args, "stream-json") {
		t.Fatalf("agy launch args %q", args)
	}
}
