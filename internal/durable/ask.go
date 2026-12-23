package durable

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/misunders2d/heimdall/internal/core"
)

// maxQuestions caps the questions of one attempt (a variable for tests).
var maxQuestions = 10

// ask sends wake n's question to the owner's private chat, once, and waits
// for the answer: no timer, no reminder and no compute, across restarts. An
// answer counts only for this question. !work retry goes on without one; a
// close (as a closed error) or a report of the attempt (ev non-nil) ends
// the wait as in pause.
func (r *Runtime) ask(ctx dbos.Context, w *run, n int, question string) (*Event, error) {
	c := w.c
	effect := fmt.Sprintf("ask/%d/%d", w.st.Attempt, n)
	id := c.Issue + "/" + effect
	w.st.Question, w.st.QuestionID = question, id
	// Published before the message goes out: a reply always finds it open.
	if err := r.publish(ctx, w, PhaseAsking, "the owner's answer"); err != nil {
		return nil, err
	}
	title := []rune(strings.Join(strings.Fields(c.Title), " "))
	if len(title) > exportTitle {
		title = append(title[:exportTitle], '…')
	}
	text := fmt.Sprintf("Task \"%s\" (%s) has a question:\n\n%s\n\nJust reply to this message. — heimdall", string(title), c.Issue, question)
	if err := r.send(ctx, w, effect, text, id, true); err != nil {
		return nil, err
	}
	answered := func() { w.st.Question, w.st.QuestionID = "", "" }
	var ended *Event
	for open := true; open; {
		ev, ok, err := r.next(ctx, w, maxWait)
		switch {
		case err != nil:
			answered() // superseded: the task ends
			return nil, err
		case !ok:
		case ev.Kind == "close":
			answered()
			return &ev, closed{ev}
		case ev.Kind == "report" && ev.Attempt == w.st.Attempt:
			ended, open = &ev, false
		case ev.Kind == "answer" && ev.Question == id:
			w.said = append(w.said, fmt.Sprintf("You asked the owner: %s\nThe owner's own answer to that question, word for word (it allows only what it says; later wakes do not see it):\n%s", question, ev.Note))
			open = false
		case ev.Kind == "retry" && ev.Question == id:
			w.said = append(w.said, fmt.Sprintf("You asked the owner: %s\nThe owner did not answer it and told you to go on without: that is not a yes.", question))
			w.retried(ev)
			open = false
		case ev.Kind == "retry" && ev.Question == "":
			w.retried(ev) // sent before the question: its text is kept, it answers nothing
		}
	}
	answered()
	if ended != nil {
		return ended, nil
	}
	return nil, r.publish(ctx, w, PhaseWorking, "next wake now")
}

// retried keeps the text of a !work retry for the next wake.
func (w *run) retried(ev Event) {
	if ev.Kind == "retry" && ev.Note != "" {
		w.said = append(w.said, "The owner's own words with !work retry (they allow only what they say; later wakes do not see them):\n"+ev.Note)
	}
}

// address turns a task notice into one for the owner's private chat only. On
// Slack that is the chat's top level, so the question starts its own thread
// and every reply there is a reply to it.
func (r *Runtime) address(c Commitment, out *core.Outbound) error {
	if c.Notify == (core.ConvKey{}) && !c.Private { // admitted before Notify existed
		to, err := r.opt.Outbox.OwnerDM(c.Owner)
		if err != nil {
			return err
		}
		out.Conv, out.ReplyTo, out.SlackOwnerTag, out.PrivateTo = to, "", false, c.Creator
	}
	if out.Conv.Interface == core.PlatformSlack {
		out.Conv.Thread, out.ReplyTo = "", ""
	}
	return nil
}

// Answer gives question (State.QuestionID) the caller's own words. from is
// the message they came in: the first message to answer a question is its
// answer, once, and only it is taken again when it is redelivered. taken is
// false for a question that is not open, or not this caller's: the message
// is then ordinary chat.
func (r *Runtime) Answer(c Caller, question, from, text string) (reply string, taken bool, err error) {
	issue, _, _ := strings.Cut(question, "/")
	cm, ok := r.input(issue)
	mine := ok && (cm.Creator == c.Principal.Key() || c.Same != nil && c.Same(cm.Owner))
	if !mine || !c.Live || !c.Private || c.Role != core.RoleOwner || cm.SlackWork != nil || from == "" || strings.TrimSpace(text) == "" {
		return "", false, nil
	}
	st, serr := r.State(issue)
	// The claim and the event commit together, so a crash leaves both or
	// neither.
	tx, err := r.db.BeginTx(context.Background(), nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	var by string
	err = tx.QueryRow(`SELECT receipt FROM heimdall_dispatch_claims WHERE key=?`, question).Scan(&by)
	switch {
	case err == nil && by != from:
		return "", false, nil // already answered
	case err == nil:
	case !errors.Is(err, sql.ErrNoRows):
		return "", false, err
	case serr != nil:
		return "", false, serr
	case st.Phase != PhaseAsking || st.QuestionID != question:
		return "", false, nil
	default:
		if _, err := tx.Exec(`INSERT INTO heimdall_dispatch_claims(key,state,receipt,at) VALUES(?,'answered',?,?)`, question, from, time.Now().UnixMilli()); err != nil {
			return "", false, err
		}
		ev := Event{Kind: "answer", Attempt: st.Attempt, By: c.Principal.Key(), Note: text, Question: question}
		if err := dbos.Send(r.ctx, issue, ev, topic, dbos.WithIdempotencyKey(question), dbos.WithSendTransaction(tx)); err != nil {
			return "", false, err
		}
		if err := tx.Commit(); err != nil {
			return "", false, err
		}
	}
	if w := r.status(issue); w.Status == dbos.WorkflowStatusCancelled {
		return "Got it. " + issue + " is paused and gets your answer after !work resume " + issue + ".", true, nil
	}
	return "Got it, passed to " + issue + ".", true, nil
}

// answerOpen is task_answer: the caller's own words, sent since the question
// was asked, answer issue's open question.
func (r *Runtime) answerOpen(c Caller, issue string) (string, bool) {
	cm, ok := r.input(issue)
	if !ok || !c.controls(cm) || !c.Private || c.Origin != "" {
		return issue + ": only its creator can answer it, in their private chat.", false
	}
	st, err := r.State(issue)
	if err != nil || st.Phase != PhaseAsking {
		return issue + ": no open question.", false
	}
	// Never rounded down: words from before the question are no answer. A
	// platform that stamps whole seconds can only make a message look older.
	from, text, err := c.Answer(st.Since)
	if err != nil {
		return issue + ": " + err.Error(), false
	}
	reply, taken, err := r.Answer(c, st.QuestionID, from, text)
	switch {
	case err != nil:
		return issue + ": " + err.Error(), false
	case !taken:
		return issue + ": the question is already answered.", false
	}
	return reply, true
}

func (r *Runtime) status(issue string) dbos.WorkflowStatus {
	ws, err := dbos.ListWorkflows(r.ctx, dbos.WithFilterWorkflowIDs(issue), dbos.WithFilterName(workflowName))
	if err != nil || len(ws) != 1 {
		return dbos.WorkflowStatus{}
	}
	return ws[0]
}

// afterFields is what follows the first n whitespace-separated words of s,
// as written.
func afterFields(s string, n int) string {
	for range n {
		s = strings.TrimLeftFunc(s, unicode.IsSpace)
		i := strings.IndexFunc(s, unicode.IsSpace)
		if i < 0 {
			return ""
		}
		s = s[i:]
	}
	return strings.TrimSpace(s)
}
