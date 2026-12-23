package router

import (
	"errors"
	"strings"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/durable"
	"github.com/misunders2d/heimdall/internal/store"
)

// answerQuestion takes row as the answer to a durable task's question: a
// plain reply, in the owner's private chat, to the message that asked it (or
// to its failover copy). It goes to the task word for word and starts no
// turn. false: not one, and row is handled as any message; commands and stop
// words keep their meaning, and a question that is answered, closed or
// another person's takes nothing.
func (c *conv) answerQuestion(row store.InboundRow, role core.Role) bool {
	w := c.r.opt.Work
	if w == nil || row.ReplyToBot == "" || !row.Private || row.Origin != core.OriginLive || row.MCPControl || role != core.RoleOwner {
		return false
	}
	if cmd := parseCommand(row.Text); cmd.Kind != cmdMessage || cmd.Harness != "" || cmd.Next {
		return false
	}
	question, err := c.r.store.QuestionAt(c.key, row.ReplyToBot, row.From.Key())
	if err == nil && question == "" {
		return false
	}
	var reply string
	taken := false
	if err == nil {
		reply, taken, err = w.Answer(durable.Caller{Principal: row.From, Role: role, Conv: c.key, MsgID: row.MsgID, Live: true, Private: true,
			Same: func(p core.Principal) bool { return c.r.opt.Access.SamePerson(p, row.From) }}, question, messageKey(row), row.Text)
	}
	if err != nil {
		c.r.log.Printf("message %d: answer to a task question not stored: %v", row.ID, err)
		reply, taken = "⚠ Your answer could not be stored; please send it again.", true
	}
	if taken {
		c.answer(row, store.CommandEnd{Detail: "task answer"}, reply)
	}
	return taken
}

// messageKey names one platform message.
func messageKey(row store.InboundRow) string {
	return row.Conv.Interface + ":" + row.Conv.Chat + ":" + row.MsgID
}

// ownWords are the person's own messages to a running live turn since a
// time, as stored (a leading !command word aside), and the first one's key.
func (r *Router) ownWords(turn int64, since time.Time) (from, text string, err error) {
	rows, err := r.store.TurnMessages(turn)
	if err != nil {
		return "", "", err
	}
	var words []string
	for _, row := range rows {
		s := parseCommand(row.Text).Text
		if row.At.Before(since) || strings.TrimSpace(s) == "" {
			continue
		}
		if from == "" {
			from = messageKey(row)
		}
		words = append(words, s)
	}
	if from == "" {
		return "", "", errors.New("the owner wrote nothing in this turn since the question was asked; ask them")
	}
	return from, strings.Join(words, "\n\n"), nil
}
