package router

import (
	"fmt"
	"strings"

	"github.com/misunders2d/heimdall/internal/durable"
)

const liveWorkChars = 2000

// liveWork is what an owner turn is told of other live work: every job run
// running or waiting to start, by name in the owner's private chat and in
// scheduled runs, as counts in shared chats; the private chat also gets the
// owner's tasks, as !work list shows them, cut at liveWorkChars. Never
// message text. "" when nothing else runs or it cannot be read.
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
		state := "waiting to start"
		if j.Running {
			running, state = running+1, "running"
		} else {
			waiting++
		}
		names = append(names, fmt.Sprintf("%q %s", j.Name, state))
	}
	tasks := ""
	if t.private && t.job == nil && c.r.opt.Work != nil {
		tasks, _ = c.r.opt.Work.Task(durable.Caller{Principal: t.from, Role: t.role, Conv: c.key, Live: true, Private: true}, "list", "", "", "")
		if strings.HasPrefix(tasks, "No tracked commitments") || strings.HasPrefix(tasks, "Commitments unavailable") || strings.HasPrefix(tasks, "!work is for") {
			tasks = ""
		}
	}
	if len(names) == 0 && tasks == "" {
		return ""
	}
	out := "[Heimdall: other live work right now, for awareness; not part of this request.]"
	switch {
	case len(names) == 0:
	case !t.private && t.job == nil:
		out += fmt.Sprintf("\nJob runs: %d running, %d waiting to start.", running, waiting)
	default:
		out += fmt.Sprintf("\nJob runs (%d running, %d waiting to start): %s", running, waiting, strings.Join(names, ", "))
	}
	if tasks != "" {
		out += "\nTasks (!work list):\n" + tasks
	}
	if r := []rune(out); len(r) > liveWorkChars {
		out = string(r[:liveWorkChars]) + "… (truncated)"
	}
	return out
}
