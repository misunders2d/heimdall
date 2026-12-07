package router

import (
	"fmt"
	"strings"

	"github.com/misunders2d/heimdall/internal/durable"
)

const liveWorkChars = 400

// liveWork is what an owner turn is told of other live work, in its turn
// context: every job run running or waiting to start, by name in the
// owner's private chat and in scheduled runs, as counts in shared chats;
// the private chat also gets how many tasks the owner has and their
// issues, pointing at task_list / !work list for the rest. Cut at
// liveWorkChars. Never message text. "" when nothing else runs or it
// cannot be read.
func (c *conv) liveWork(t *turn) string {
	jobs, err := c.r.store.LiveJobs()
	if err != nil {
		return ""
	}
	var names []string
	running, waiting := 0, 0
	for _, j := range jobs {
		if t.job != nil && j.Run == t.job.Run {
			continue
		}
		state := "waiting"
		if j.Running {
			running, state = running+1, "running"
		} else {
			waiting++
		}
		names = append(names, fmt.Sprintf("%q %s", j.Name, state))
	}
	var issues []string
	if t.private && t.job == nil && c.r.opt.Work != nil {
		list, _ := c.r.opt.Work.Task(durable.Caller{Principal: t.from, Role: t.role, Conv: c.key, Live: true, Private: true}, "list", "", "", "")
		if !strings.HasPrefix(list, "No tracked commitments") && !strings.HasPrefix(list, "Commitments unavailable") && !strings.HasPrefix(list, "!work is for") {
			for _, line := range strings.Split(list, "\n") {
				if f := strings.Fields(line); len(f) > 0 {
					issues = append(issues, f[0])
				}
			}
		}
	}
	if len(names) == 0 && len(issues) == 0 {
		return ""
	}
	out := "[Heimdall: other live work, for awareness only."
	switch {
	case len(names) == 0:
	case !t.private && t.job == nil:
		out += fmt.Sprintf(" Job runs: %d running, %d waiting.", running, waiting)
	default:
		out += fmt.Sprintf(" Job runs: %s.", strings.Join(names, ", "))
	}
	if len(issues) > 0 {
		out += fmt.Sprintf(" Tasks (%d): %s; details via task_list or !work list.", len(issues), strings.Join(issues, ", "))
	}
	out += "]"
	if r := []rune(out); len(r) > liveWorkChars {
		out = string(r[:liveWorkChars-2]) + "…]"
	}
	return out
}
