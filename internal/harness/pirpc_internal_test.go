package harness

import (
	"io"
	"slices"
	"strings"
	"testing"
)

const ompInitialAnswer = `{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","content":"initial answer"}}
{"type":"agent_end"}
`

func TestOMPStdinStaysOpenUntilSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, pending, terminal string
		answers                 []string
	}{
		{
			name:     "prompt_result",
			terminal: `{"type":"prompt_result","id":"` + initialID + `","status":"completed","sessionSettled":true}` + "\n",
			answers:  []string{"initial answer"},
		},
		{
			name: "session_settled",
			pending: `{"type":"prompt_result","id":"` + initialID + `","status":"completed","sessionSettled":false}
{"type":"message_end","message":{"role":"assistant","content":"late answer"}}
{"type":"agent_end"}
`,
			terminal: `{"type":"session_settled"}` + "\n",
			answers:  []string{"initial answer", "late answer"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, stdin := io.Pipe()
			drained := make(chan struct{})
			go func() {
				defer close(drained)
				_, _ = io.Copy(io.Discard, reader)
			}()
			t.Cleanup(func() {
				_ = stdin.Close()
				<-drained
				_ = reader.Close()
			})
			b := &piRPCBridge{ctx: t.Context(), input: stdin, omp: true, ready: make(chan struct{}), answered: make(chan struct{})}
			probeOpen := func(after string) {
				t.Helper()
				if _, err := io.WriteString(b.input, "probe\n"); err != nil {
					t.Fatalf("stdin after %s: %v", after, err)
				}
				if b.settled() {
					t.Fatalf("bridge settled after %s", after)
				}
			}

			_, _ = b.Write([]byte(ompInitialAnswer))
			probeOpen("agent_end")
			if tc.pending != "" {
				_, _ = b.Write([]byte(tc.pending))
				probeOpen("unsettled prompt_result and late answer")
			}
			_, _ = b.Write([]byte(tc.terminal))
			got := b.outcome()
			if got.failure != "" || got.answer != strings.Join(tc.answers, "\n\n") || !slices.Equal(got.answers, tc.answers) {
				t.Fatalf("outcome after settlement: %+v", got)
			}
			if _, err := io.WriteString(b.input, "probe\n"); err != io.ErrClosedPipe {
				t.Fatalf("stdin after publish: got %v, want %v", err, io.ErrClosedPipe)
			}
		})
	}
}

func TestOMPExitWithoutSettlementFails(t *testing.T) {
	reader, stdin := io.Pipe()
	defer reader.Close()
	defer stdin.Close()
	b := &piRPCBridge{ctx: t.Context(), input: stdin, omp: true, ready: make(chan struct{}), answered: make(chan struct{})}
	_, _ = b.Write([]byte(ompInitialAnswer))
	b.finish()
	got := b.outcome()
	if got.failure != "OMP ended before its request settled" || got.answer != "" {
		t.Fatalf("outcome after exit without settlement: %+v", got)
	}
}
