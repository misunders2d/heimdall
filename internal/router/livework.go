package router

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/durable"
)

const (
	liveWorkLines = 20
	liveWorkChars = 2000
)

// liveWork is what an owner turn is told of all live work: running turns
// on every engine, job runs waiting to start and open durable tasks. The
// owner's private chat sees each item; a scheduled run sees chats and jobs
// but no task lines; a shared chat only counts by engine, state and kind.
// Never message text. "" when nothing else runs or it cannot be read.
func (c *conv) liveWork(t *turn) string {
	runs, err := c.r.store.LiveRuns(liveWorkLines + 1)
	if err != nil {
		return ""
	}
	var tasks []durable.TaskRow
	if c.r.opt.Work != nil {
		if b, err := c.r.opt.Work.Export(time.Now()); err == nil {
			var v struct {
				Tasks []durable.TaskRow `json:"tasks"`
			}
			_ = json.Unmarshal(b, &v)
			tasks = v.Tasks
		}
		tasks = slices.DeleteFunc(tasks, func(r durable.TaskRow) bool { return r.Phase == durable.PhaseClosed || r.Phase == "cancelled" })
	}
	var lines []string
	counts := map[string]int{}
	for _, r := range runs {
		if r.Turn == t.id {
			continue
		}
		kind, state := "chat turn", "running on "+or(r.Harness, "an engine starting")
		switch {
		case r.Turn == 0:
			kind, state = "job run", "waiting to start"
		case r.Job != "":
			kind = "job run"
		}
		counts[kind+" "+state]++
		line := "- " + kind
		if r.Job != "" {
			line += fmt.Sprintf(" %q", r.Job)
		} else {
			line += " in " + r.Conv.String()
			if r.Role != core.RoleOwner {
				line += " (" + string(r.Role) + ")"
			}
		}
		line += ", " + state
		if r.Attempt > 1 {
			line += fmt.Sprintf(", attempt %d", r.Attempt)
		}
		lines = append(lines, line+", since "+r.Since.UTC().Format("2006-01-02 15:04 UTC"))
	}
	for _, r := range tasks {
		counts["task "+r.Phase]++
		if t.job == nil {
			lines = append(lines, fmt.Sprintf("- task %s %q, %s, since %s", r.ID, r.Title, r.Phase, r.Since))
		}
	}
	if len(counts) == 0 {
		return ""
	}
	head := "[Heimdall: other live work right now, for awareness; not part of this request.]"
	if !t.private && t.job == nil {
		keys := slices.Sorted(maps.Keys(counts))
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = fmt.Sprintf("%d %s", counts[k], k)
		}
		return head + "\n" + strings.Join(parts, "; ")
	}
	out, truncated := head, false
	for i, l := range lines {
		if i >= liveWorkLines || len(out)+1+len(l) > liveWorkChars {
			truncated = true
			break
		}
		out += "\n" + l
	}
	if truncated || len(runs) > liveWorkLines {
		out += "\n(truncated)"
	}
	return out
}
