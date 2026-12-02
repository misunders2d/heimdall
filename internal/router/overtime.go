package router

import (
	"context"
	"fmt"
	"strings"

	"github.com/misunders2d/heimdall/internal/harness"
)

// overtimeInput is the whole input of a turn continued after its time
// limit: the session already holds the request and what was done.
const overtimeInput = "Your time limit was hit and the run was stopped mid-work. Check what you already did (posts, edits, sends, files) and do not repeat it; finish the remaining steps now."

// overtimeLine is the one status line a live chat gets when its turn is
// continued; scheduled runs send no progress messages.
const overtimeLine = "Took longer than its limit; continuing where it stopped. — heimdall"

// overtimeResume continues a turn its time limit stopped after it started:
// the same engine resumes the same native session with overtimeInput and a
// fresh time budget, at most harness.OvertimeResumes times. Nothing the turn
// delivered is sent again; its reply is sent once, when it ends. Never for a
// stop, reset, shutdown or panic, a turn that never started (no session to
// resume), a turn whose engine reported no native session, a review or
// durable wake (durable continues cut-off wakes itself), a restart
// recovery, native background work, a rerun_on_timeout job (its own repeat
// rule) or a job run that is no longer current or held by a drain.
func (c *conv) overtimeResume(ctx context.Context, t *turn, d *doneEvent) bool {
	res := d.res
	if !res.Cancelled || !res.Cause.Limited() || !res.Ready || ctx.Err() != nil || t.stopped.Load() || t.reset || d.panicked ||
		d.harness == "" || t.review != nil || t.resume != nil || t.detached || t.overtime >= harness.OvertimeResumes {
		return false
	}
	if t.job != nil && (t.job.Def.RerunOnTimeout || c.r.opt.Jobs == nil || !c.r.opt.Jobs.MayContinue(t.job)) {
		return false
	}
	session := res.SessionID
	if session == "" {
		session, _, _ = c.r.store.Session(c.key, t.who, d.harness)
	}
	if session == "" {
		return false // nothing to resume: the turn fails as before
	}
	t.mu.Lock()
	run := t.run
	t.toolStarted = false
	t.mu.Unlock()
	if t.overtimeEnd == nil {
		end := *d
		t.overtimeEnd = &end
	}
	t.overtime++
	t.overtimeSession = session
	t.candidates = []string{d.harness}
	t.done, t.ready, t.harness = nil, false, ""
	t.doneSent.Store(false)
	c.r.log.Printf("turn %d in %s: %s hit its %s limit; continuing its session (%d of %d)", t.id, c.key, d.harness, res.Cause, t.overtime, harness.OvertimeResumes)
	if t.overtime == 1 && t.job == nil {
		c.reply(t.batch[0].row, overtimeLine)
	}
	go func() {
		// The stopped process must be gone before its session is resumed.
		if run != nil {
			select {
			case <-run.Exited():
			case <-ctx.Done():
				return
			}
		}
		c.runTurn(ctx, t, t.batch)
	}()
	return true
}

// overtimes is "1 time" or "N times".
func overtimes(n int) string {
	if n == 1 {
		return "1 time"
	}
	return fmt.Sprintf("%d times", n)
}

// overtimeContext is a continuation's context: the outbox note and the
// verified identity frame of each message the turn took, as every input
// handed to a harness carries them.
func (c *conv) overtimeContext(t *turn, batch []item) string {
	var parts []string
	if note := c.outboxNote(t); note != "" && t.review == nil {
		parts = append(parts, note)
	}
	for _, it := range batch {
		parts = append(parts, frameContext(it))
	}
	return strings.Join(parts, "\n\n")
}
