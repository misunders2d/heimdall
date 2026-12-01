package slack

import (
	"context"
	"testing"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/router"
)

// A failed turn's reply says what happened; its "could not complete"
// status is removed once that reply lands, so the thread shows one message.
func TestFailedTurnStatusDeletedAfterReply(t *testing.T) {
	for _, phase := range []string{"failed", "needs_human"} {
		t.Run(phase, func(t *testing.T) {
			f := newSlackFake(t)
			s, st := readySlack(t, f)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			conv := core.ConvKey{Interface: "slack", Chat: "C1", Thread: "1000.000001"}
			s.ObserveTurn(ctx, router.TurnEvent{ID: 9, Conv: conv, Phase: "start"})
			waitFor(t, "status post", func() bool { return len(f.all("chat.postMessage")) == 1 })
			s.ObserveTurn(ctx, router.TurnEvent{ID: 9, Conv: conv, Phase: phase})
			s.mu.Lock()
			u := s.progress[9]
			s.mu.Unlock()
			<-u.done
			if err := s.Send(ctx, core.Outbound{ID: 90, TurnID: 9, Conv: conv, Text: "⚠ omp could not finish this: the connection to the AI service dropped."}); err != nil {
				t.Fatal(err)
			}
			if len(f.all("chat.delete")) != 1 {
				t.Fatal("failed status kept beside the failure reply")
			}
			if _, ok, err := st.Progress(9); err != nil || ok {
				t.Fatal("progress retained after cleanup")
			}
		})
	}
}
