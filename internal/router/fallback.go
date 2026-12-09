package router

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/harness"
)

// connectionLost matches a provider stream that dropped, as engines report
// it (OMP: "The socket connection was closed unexpectedly").
var connectionLost = regexp.MustCompile(`(?i)socket|econnreset|econnrefused|connection (?:was )?(?:closed|reset|refused|lost|dropped)|network error|fetch failed|stream (?:error|closed|disconnected)`)

// telemetry: engines whose adapters report native tool starts, so "no tool
// started" is evidence (AGY: ACP tool_call updates).
var telemetry = map[string]bool{"pi": true, "omp": true, "claude": true, "codex": true, "agy": true}

// fallback picks the engine that finishes an employee's live turn its
// engine could not: Claude's native safety check refused a step, or the
// provider connection dropped before any native tool started. Once per
// turn, in harness order, only engines after the one that ran and enabled
// for employees. Never for a chosen engine (!use, !<harness>), a turn that
// took follow-up messages, a stopped turn, or scheduled and review turns.
// Owner runs continue instead (continue.go). "" means the turn ends as
// usual.
func (c *conv) fallback(t *turn, d *doneEvent) (next, line, note string) {
	res := d.res
	if t.role != core.RoleEmployee || t.job != nil || t.review != nil || t.detached || t.explicit || t.fellBack || t.reset ||
		t.stopped.Load() || d.panicked || d.harness == "" || res.Cancelled || t.steered > 0 {
		return "", "", ""
	}
	t.mu.Lock()
	tool := t.toolStarted
	t.mu.Unlock()
	switch {
	case res.Refusal != "":
	case res.Failure != "" && res.Answer == "" && !tool && telemetry[d.harness] && connectionLost.MatchString(res.Failure):
	default:
		return "", "", ""
	}
	i := slices.Index(t.candidates, d.harness)
	if i < 0 {
		return "", "", ""
	}
	for _, h := range t.candidates[i+1:] {
		if h == d.harness || !slices.Contains(c.r.opt.EmployeeHarnesses, h) {
			continue
		}
		next = h
		break
	}
	if next == "" {
		return "", "", ""
	}
	if res.Refusal != "" {
		line = engineName(d.harness) + " was blocked; finishing with " + next + ". — heimdall"
		note = "Note from Heimdall: the previous engine (" + d.harness + ") was blocked by its own safety check on " + res.Refusal + " and did not finish this request. Finish it. It may already have done part of the work, so check before repeating any step."
		if a := strings.TrimSpace(c.r.scrub(res.Answer)); a != "" {
			if r := []rune(a); len(r) > 2000 {
				a = string(r[:2000]) + "…"
			}
			note += " Its last reply, so you do not repeat a send or change it already made:\n" + a
		}
	} else {
		line = engineName(d.harness) + " lost its connection; finishing with " + next + ". — heimdall"
		note = "Note from Heimdall: the previous engine (" + d.harness + ") lost its provider connection before running any tools. Handle this request from the start."
	}
	return next, line, note
}

// fallBack hands the turn to next: the first engine's answer and files are
// dropped, the caller gets one plain line, and the turn runs again from
// next on, with note. The first engine's native session stays marked in
// progress, so its next turn there does not resume it blindly.
func (c *conv) fallBack(ctx context.Context, t *turn, d *doneEvent, next, line, note string) {
	t.mu.Lock()
	run, dir := t.run, t.dir
	t.toolStarted = false // t.run stays until the next engine replaces it: a stop still reaches it
	t.mu.Unlock()
	removeFiles(d.files)
	if dir != nil {
		// Files the first engine left are not the next engine's to send.
		entries, _ := os.ReadDir(dir.Outbox())
		for _, en := range entries {
			_ = os.RemoveAll(filepath.Join(dir.Outbox(), en.Name()))
		}
	}
	c.r.log.Printf("turn %d in %s: %s did not finish; the turn moves to %s", t.id, c.key, d.harness, next)
	t.candidates = t.candidates[slices.Index(t.candidates, next):]
	t.fellBack, t.fallbackNote = true, note
	t.done, t.ready, t.harness = nil, false, ""
	t.doneSent.Store(int64(t.attempt - 1)) // the same attempt runs again
	c.reply(t.batch[0].row, line)
	go func() {
		if run != nil && !run.Warm() {
			select {
			case <-run.Exited():
			case <-ctx.Done():
				return
			}
		}
		c.runTurn(ctx, t, t.batch, t.attempt)
	}()
}

// refusalNote is the one plain line for a refusal the turn could not leave
// its engine for.
func refusalNote(t *turn, engine string, res harness.Result) string {
	why := "no other engine was available to finish it"
	switch {
	case t.explicit:
		why = "this conversation is set to that engine, so it was not handed to another"
	case t.steered > 0 || t.detached:
		why = "it had already taken follow-up messages, so it was not handed to another engine"
	case t.fellBack:
		why = "it was already the second engine for this request"
	}
	return engineName(engine) + "'s safety check blocked " + res.Refusal + "; " + why
}

func engineName(h string) string {
	if h == "claude" {
		return "Claude"
	}
	return h
}

// plainKinds are failure kinds in plain words, first match wins; the
// technical reason stays in the turn record.
var plainKinds = []struct {
	re   *regexp.Regexp
	text string
}{
	{connectionLost, "the connection to the AI service dropped"},
	{regexp.MustCompile(`(?i)context window|context length|too many tokens|maximum context|input exceeds|exceeds the context|token limit`), "the conversation got too long (send reset to start fresh)"},
	{regexp.MustCompile(`(?i)timeout|timed out|deadline`), "the AI service took too long to answer"},
	{regexp.MustCompile(`(?i)overload|service_unavailable|unavailable|rate limit|429`), "the AI service is busy or unavailable right now"},
	{regexp.MustCompile(`(?i)server_error|server error|\b5\d\d\b`), "the AI service had an internal error"},
	{regexp.MustCompile(`(?i)enoent|eacces|eperm|lstat|mcp config|no such file or directory`), "the engine is not set up correctly on the server"},
}

// plainFailure is a failed turn's reason in plain words.
func plainFailure(why string) string {
	for _, k := range plainKinds {
		if k.re.MatchString(why) {
			return k.text
		}
	}
	return "the engine stopped with an error"
}
