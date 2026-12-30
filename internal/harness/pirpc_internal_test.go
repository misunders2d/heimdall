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

// OMP with strict Advisor catch-up emits the draft, the native Advisor
// message and the revision inside a single run before prompt_result.
func TestOMPAdvisorRevision(t *testing.T) {
	const draft = `{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","content":"draft","stopReason":"stop"}}
`
	const advisor = `{"type":"message_start","message":{"role":"custom","customType":"advisor","attribution":"agent"}}
`
	const final = `{"type":"message_end","message":{"role":"assistant","content":"final","stopReason":"stop"}}
`
	const steer = `{"type":"message_start","messageId":"u","message":{"role":"user","content":"another question","steering":true,"attribution":"user"}}
`
	const settled = `{"type":"agent_end"}
{"type":"prompt_result","id":"heimdall-initial","status":"completed","sessionSettled":true}
`
	t.Run("without review overlay", func(t *testing.T) {
		b := &piRPCBridge{ctx: t.Context(), warm: true, omp: true, ready: make(chan struct{}), answered: make(chan struct{})}
		_, _ = b.Write([]byte(draft + advisor + final + settled))
		if got := b.outcome(); !slices.Equal(got.answers, []string{"draft", "final"}) {
			t.Fatalf("unexpected replacement: %+v", got)
		}
	})
	for _, tc := range []struct {
		name, events string
		want         []string
	}{
		{"revision", advisor + final, []string{"final"}},
		{"no revision", advisor, []string{"draft"}},
		{"unmarked follow-up", final, []string{"draft", "final"}},
		{"new user input", advisor + steer + final, []string{"draft", "final"}},
		{"revision after steer", steer + final + advisor + final, []string{"draft", "final"}},
		{"unrelated extension", strings.Replace(advisor, "advisor", "other", 1) + final, []string{"draft", "final"}},
		{"untrusted attribution", strings.Replace(advisor, "agent", "user", 1) + final, []string{"draft", "final"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &piRPCBridge{ctx: t.Context(), warm: true, omp: true, reviewAnswer: true, ready: make(chan struct{}), answered: make(chan struct{}),
				pending: map[string]*pendingSteer{"u": {text: "another question", result: make(chan SteerOutcome, 1)}}, seen: map[string]string{}}
			_, _ = b.Write([]byte(draft + tc.events))
			if b.settled() || b.outcome().answer != "" {
				t.Fatal("published before settlement")
			}
			_, _ = b.Write([]byte(settled))
			got := b.outcome()
			if got.failure != "" || !slices.Equal(got.answers, tc.want) || got.answer != strings.Join(tc.want, "\n\n") {
				t.Fatalf("got %+v, want %q", got, tc.want)
			}
		})
	}
}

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
