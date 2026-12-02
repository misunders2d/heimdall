package scheduler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/store"
)

// A run cut off after its scheduler request committed but before the answer
// reached the engine: the continuing engine gets the exact request (the
// native record's heimdall_scheduler call, request_id included) and sends it
// again. The scheduler answers with the saved result; nothing applies twice.
func TestControlLostResponseExactReplayAppliesOnce(t *testing.T) {
	r, c := controlRig(t)
	ctx := context.Background()
	id := r.add(asBoss, `{"name":"report","schedule":{"every":"1h"},"prompt":"synthetic"}`)
	since := time.Now().Add(-time.Second)
	exact := `{"action":"pause","id":"` + id + `","request_id":"pause-7"}`
	request := func() ControlRequest {
		var req ControlRequest
		if err := json.Unmarshal([]byte(exact), &req); err != nil {
			t.Fatal(err)
		}
		return req
	}
	first := c.executeBound(ctx, 1234, request()) // committed; the response is lost
	if first.Error != "" || !first.Changed || r.job(id).State != store.JobPaused {
		t.Fatal(first, r.job(id).State)
	}
	sent := len(r.sent())
	committed, err := r.st.ControlsSince(boss.Key(), since)
	if err != nil || len(committed) != 1 || committed[0] != "pause "+id+" (request_id pause-7)" {
		t.Fatal(committed, err)
	}
	// The owner resumes the job meanwhile; the replay must not pause it again.
	if got := c.executeBound(ctx, 1234, ControlRequest{Action: "resume", ID: id, RequestID: "resume-1"}); got.Error != "" || !got.Changed {
		t.Fatal(got)
	}
	again := c.executeBound(ctx, 1234, request())
	if again != first {
		t.Fatalf("replay = %+v, want the saved %+v", again, first)
	}
	if r.job(id).State == store.JobPaused {
		t.Fatal("exact replay applied the pause twice")
	}
	if got := len(r.sent()); got != sent {
		t.Fatalf("replay sent %d more messages", got-sent)
	}
	if committed, _ := r.st.ControlsSince(boss.Key(), since); len(committed) != 2 || !strings.Contains(committed[1], "resume-1") {
		t.Fatal(committed)
	}
}
