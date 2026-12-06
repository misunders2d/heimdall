package router

import (
	"strings"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/scheduler"
)

// instructions are a launch's session rules: Pi, OMP and Claude get them as
// --append-system-prompt, Codex as developerInstructions, AGY (no such
// channel) ahead of its prompt. They depend only on what is fixed for a
// conversation, its caller, role and privacy: the interface, the
// conversation's class (live chat, scheduled job, review, Secretary draft)
// and static configuration. Never on the message, a resumed session, a
// fallback, a continuation or an MCP control, so they stay byte-identical
// turn after turn: a warm worker keeps its launch fingerprint and the
// provider keeps its cached prefix. Per-turn facts go in turn context.
func (c *conv) instructions(t *turn) string {
	var parts []string
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	iface := c.r.ifaces[c.key.Interface]
	if p, ok := iface.(Prompter); ok {
		add(p.PromptNote())
	}
	live := t.job == nil && t.review == nil
	if r, ok := iface.(Reactor); ok && live {
		add(r.ReactionRule())
	}
	if c.sendsFiles() && t.review == nil {
		add(filesRule)
	}
	// A Secretary draft never schedules (core.OriginSecretary).
	if !live || core.SecretaryThread(c.key) {
		return strings.Join(parts, "\n\n")
	}
	if c.r.opt.Jobs != nil {
		if t.role == core.RoleOwner {
			add(scheduler.OwnerNote)
			if c.r.opt.Jobs.TaskIntake && c.r.opt.Work != nil {
				add(scheduler.TaskNote)
			}
		} else {
			add(scheduler.Note)
		}
	}
	if cmd := c.r.opt.SlackWatchCommand; cmd != "" && t.role == core.RoleOwner && t.private {
		add(slackWatchNote(cmd))
	}
	return strings.Join(parts, "\n\n")
}
