package durable

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/misunders2d/heimdall/internal/core"
)

// Caller is the verified live message behind a command, built by the router
// from stored ingress exactly as for !job. Nothing in the command text can
// change who it is or where replies go.
type Caller struct {
	Principal core.Principal
	Role      core.Role
	Conv      core.ConvKey
	MsgID     string
	Live      bool // core.OriginLive: a real person's message, not a scheduled run
	Private   bool // the stored ingress is the caller's private chat with the bot
	// SlackOwnerTag: the stored ingress is the owner's admitted Slack bot tag.
	SlackOwnerTag bool
	// The interface-verified native OAuth actor of the stored message: the
	// creator's own native sign-ins (as for !job runs); never role authority.
	OAuthActor, OAuthInstallation string
	// Origin names a registration source that is not a live chat message
	// (the owner-trusted T3 launcher); empty for messages and person turns.
	Origin string
	// Same reports whether a creator is this caller's own person (identity
	// aliases); only task_wake and answers use it. Nil: exact creator only.
	Same func(core.Principal) bool
	// Answer reads the caller's own words behind a task_answer, written since
	// a time, and the message they came in. Set only for a live chat turn.
	Answer func(since time.Time) (from, text string, err error)
}

// sees reports whether c may see cm. As for !job: in the creator's private
// chat, all of the creator's commitments; elsewhere only commitments routed
// to this exact conversation.
func (c Caller) sees(cm Commitment) bool {
	if c.Private && cm.Creator == c.Principal.Key() {
		return true
	}
	return cm.Route == c.Conv
}

// controls reports whether c may change cm: it must see it and be its
// creator.
func (c Caller) controls(cm Commitment) bool { return c.sees(cm) && cm.Creator == c.Principal.Key() }

const usage = `!work — durable commitments (owner only; Linear is canonical).
Slice 1 is PARTIAL: a configured T3 observer turns finished worker runs into reports; with supervisor_review a server-initiated review turn gives the verdict, otherwise verdicts come from you; with t3_dispatch each attempt is sent to its t3: worker, never resent (laptop tests only; docs/durable.md).
!work [list]
!work show ISSUE
!work add ISSUE [worker=REF] [resource=NAME] [gate=git:/repo]... title [| next: authorized work left after acceptance]
!work report ISSUE evidence…   (worker result for the current attempt; unaccepted until verified)
!work accept ISSUE | !work reject ISSUE reason…
!work retry ISSUE [text for its next wake]   (a held task, or go on without answering its question)
!work pause ISSUE | !work resume ISSUE   (owner pause never expires)
!work close ISSUE [note…]`

// Task is the durable-task surface of the scheduler control for a bound
// live owner turn: "answer" (ask.go), "add" (a plain title only: no worker, resource, gate or
// next step can come from a tool call), "list", "show", and the creator's
// own "pause", "resume" and "close" (no note). It is the same path as !work,
// with the same live-owner and creator rules; changed reports a new
// commitment or an applied pause, resume or close. requestID is the
// control's stable request id: a close is keyed by it as a chat close is by
// its message, so a retried request is one event.
func (r *Runtime) Task(c Caller, action, issue, title, requestID string) (reply string, changed bool) {
	switch action {
	case "intake":
		return r.intake(c, issue)
	case "intake_done":
		return r.intakeDone(c, issue)
	case "list":
		return r.Command(c, "list"), false
	case "show":
		return r.Command(c, "show "+issue), false
	case "pause", "resume", "close":
		if strings.ContainsAny(issue, " \t\r\n") || requestID == "" {
			return "Unsupported task action.", false
		}
		if action == "close" {
			c.MsgID = "control:" + requestID
		}
		reply = r.Command(c, action+" "+issue)
		up := strings.ToUpper(issue)
		return reply, reply == "Sent close to "+up+"." || strings.HasPrefix(reply, up+" paused by owner.") || reply == up+" resumed."
	case "wake":
		if strings.ContainsAny(issue, " \t\r\n") || requestID == "" {
			return "Unsupported task action.", false
		}
		reply = r.Wake(c, strings.ToUpper(issue))
		return reply, reply == "Sent wake to "+strings.ToUpper(issue)+"."
	case "answer":
		if strings.ContainsAny(issue, " \t\r\n") || c.Answer == nil {
			return "Unsupported task action.", false
		}
		return r.answerOpen(c, strings.ToUpper(issue))
	case "add":
		f := strings.Fields(title)
		// Checked as Command re-splits it (whitespace collapsed to single
		// spaces), so "|  next:" or "|\tnext:" cannot smuggle a next step.
		if len(f) == 0 || strings.Contains(f[0], "=") || strings.Contains(strings.Join(f, " "), "| next:") || strings.ContainsAny(issue, " \t\r\n") {
			return "A task needs a plain title: no worker, resource, gate or next step from a tool call.", false
		}
		reply = r.Command(c, "add "+issue+" "+title)
		return reply, strings.HasPrefix(reply, "Tracking ")
	}
	return "Unsupported task action.", false
}

// Command answers one !work command. Only live owner messages act.
func (r *Runtime) Command(c Caller, text string) string {
	if !c.Live || c.Role != core.RoleOwner {
		return "!work is for the owner's live messages only."
	}
	f, words := strings.Fields(text), 2
	if len(f) > 0 && strings.EqualFold(f[0], "work") {
		f, words = f[1:], 3
	}
	if len(f) == 0 || strings.EqualFold(f[0], "list") {
		return r.list(c)
	}
	sub := strings.ToLower(f[0])
	if sub == "help" || len(f) < 2 {
		return usage
	}
	issue := strings.ToUpper(f[1])
	if !IssuePattern.MatchString(issue) && !(sub != "add" && slackWorkID.MatchString(issue)) {
		return "Not a Linear issue identifier: " + f[1]
	}
	rest := strings.Join(f[2:], " ")
	if sub == "add" && strings.HasPrefix(issue, "T3-") {
		return "T3-<n> ids are reserved for T3 requests."
	}
	var err error
	if sub != "add" {
		cm, ok := r.input(issue)
		if !ok || !c.sees(cm) {
			return issue + " is not tracked here."
		}
		if sub != "show" && !c.controls(cm) {
			return issue + ": only its creator can change it."
		}
	}
	switch sub {
	case "show":
		return r.show(issue, c.Private)
	case "add":
		var cm Commitment
		if cm, err = parseAdd(c, issue, f[2:]); err == nil {
			err = r.notify(&cm)
		}
		if err == nil {
			var existing bool
			if existing, err = r.Admit(cm); err == nil {
				if existing {
					if cur, ok := r.input(issue); ok && c.sees(cur) {
						return issue + " is already tracked:\n" + r.show(issue, c.Private)
					}
					return issue + " is already tracked elsewhere."
				}
				return "Tracking " + issue + " (" + r.linearURL(issue) + "). It stays visible until closed."
			}
		}
	case "report", "accept", "reject", "close", "retry":
		if sub == "report" && rest == "" {
			return "A report needs evidence."
		}
		ev := Event{Kind: sub, By: c.Principal.Key(), Note: rest}
		if sub == "report" {
			ev.Evidence, ev.Note = rest, ""
		}
		if sub == "retry" {
			ev.Note = afterFields(text, words) // for the next wake, word for word
		}
		if err = r.Signal(issue, ev, c.Conv.Interface+":"+c.Conv.Chat+":"+c.MsgID); err == nil {
			return "Sent " + sub + " to " + issue + "."
		}
	case "pause":
		if err = r.Pause(issue, c.Principal.Key()); err == nil {
			return issue + " paused by owner. It stays paused until !work resume " + issue + "."
		}
	case "resume":
		if err = r.Resume(issue); err == nil {
			return issue + " resumed."
		}
	default:
		return usage
	}
	return issue + ": " + err.Error()
}

func parseAdd(c Caller, issue string, args []string) (Commitment, error) {
	cm := Commitment{Issue: issue, Creator: c.Principal.Key(), Owner: c.Principal, OAuthActor: c.OAuthActor, OAuthInstallation: c.OAuthInstallation, Route: c.Conv, Private: c.Private, SlackOwnerTag: c.SlackOwnerTag, ReplyTo: c.MsgID, Resource: defaultRes, Origin: c.Origin}
	var title []string
	for i, a := range args {
		k, v, ok := strings.Cut(a, "=")
		switch {
		case ok && k == "worker" && len(title) == 0:
			cm.Worker = v
		case ok && k == "resource" && len(title) == 0:
			cm.Resource = v
		case ok && k == "gate" && len(title) == 0:
			cm.Gates = append(cm.Gates, v)
		default:
			title = args[i:]
		}
		if len(title) > 0 {
			break
		}
	}
	t := strings.Join(title, " ")
	if before, after, ok := strings.Cut(t, "| next:"); ok {
		t, cm.Next = strings.TrimSpace(before), strings.TrimSpace(after)
	}
	cm.Title, cm.Brief = t, issue+": "+t
	if cm.Title == "" {
		return cm, errors.New("a title is required")
	}
	for _, g := range cm.Gates {
		if !strings.HasPrefix(g, "git:/") {
			return cm, fmt.Errorf("unknown gate %q (supported: git:/absolute/repo)", g)
		}
	}
	return cm, nil
}

// notify binds the notices of a commitment admitted outside its creator's
// private chat to that private chat (owner, 2026-12-10: task lines never go
// to a colleague's DM or a team channel). Without one it is refused: its
// notices would reach nobody.
func (r *Runtime) notify(cm *Commitment) error {
	if cm.Private {
		return nil
	}
	if _, ok := r.input(cm.Issue); ok {
		return nil // already tracked: Admit says so
	}
	to, err := r.opt.Outbox.OwnerDM(cm.Owner)
	if err != nil {
		return errors.New("not tracked: task notices go to your private chat with me and there is none yet. Message me privately once, then add it again")
	}
	cm.Notify = to
	return nil
}

// Admit durably admits cm: when it returns, the commitment is committed to
// durable.db and queued on its resource. A repeated issue returns the
// existing commitment unchanged (existing=true).
func (r *Runtime) Admit(cm Commitment) (existing bool, err error) {
	if _, ok := r.queues[cm.Resource]; !ok {
		return false, fmt.Errorf("unknown resource %q", cm.Resource)
	}
	if _, err := dbos.RetrieveWorkflow[State](r.ctx, cm.Issue); err == nil {
		return true, nil
	}
	// Not queued: waiting holds no capacity. Only dispatch is queued.
	_, err = dbos.RunWorkflow(r.ctx, r.commitment, cm, dbos.WithWorkflowID(cm.Issue))
	return false, err
}

// Signal delivers an attributed event. key is the source message identity:
// DBOS stores it at most once, so a redelivered message is not a second event.
func (r *Runtime) Signal(issue string, ev Event, key string) error {
	if _, err := dbos.RetrieveWorkflow[State](r.ctx, issue); err != nil {
		return errors.New("not tracked")
	}
	if ev.Kind != "close" {
		st, err := r.State(issue)
		ev.Attempt = st.Attempt
		if err != nil || st.Attempt == 0 {
			return errors.New("not started yet (queued)")
		}
		if ev.Kind == "retry" && st.Phase == PhaseAsking {
			ev.Question = st.QuestionID
		}
	}
	return dbos.Send(r.ctx, issue, ev, topic, dbos.WithIdempotencyKey(key))
}

// Wake ends an assistant task's wait now, so its next wake runs at once
// (task_wake). It carries no text. The caller is the creator or, while an
// owner, the same person under another identity (a Slack-bound T3 caller
// for a Telegram-made task). Only a running task in the working phase
// takes it. The key is the attempt's latest wake: every signal until the
// next wake starts is one event, so exactly one more wake follows.
func (r *Runtime) Wake(c Caller, issue string) string {
	if !c.Live || c.Role != core.RoleOwner {
		return "!work is for the owner's live messages only."
	}
	ws, err := dbos.ListWorkflows(r.ctx, dbos.WithFilterWorkflowIDs(issue), dbos.WithFilterName(workflowName), dbos.WithFilterLoadInput(true))
	var cm Commitment
	ok := err == nil && len(ws) == 1
	if ok {
		cm, ok = decodeInput(ws[0].Input)
	}
	mine := ok && (cm.Creator == c.Principal.Key() || c.Same != nil && c.Same(cm.Owner))
	if !mine || !c.Private && cm.Route != c.Conv {
		return issue + " is not tracked here."
	}
	if cm.Worker != "" || cm.Intake != nil || r.opt.Assistant == nil {
		return issue + ": not woken by your assistant; task_wake wakes only those tasks."
	}
	return r.signalWake(issue, ws[0], c.Principal.Key())
}

// signalWake ends a running task's wait in its working phase now. The key
// is the attempt's latest wake: every signal until the next wake starts is
// one event.
func (r *Runtime) signalWake(issue string, w dbos.WorkflowStatus, by string) string {
	key, attempt, _, refused, _ := r.wakeKey(issue, w)
	if refused != "" {
		return refused
	}
	ev := Event{Attempt: attempt, By: by, Wake: true}
	if err := dbos.Send(r.ctx, issue, ev, topic, dbos.WithIdempotencyKey(key)); err != nil {
		return issue + ": " + err.Error()
	}
	return "Sent wake to " + issue + "."
}

// wakeKey reads whether a task takes a wake now and its key: the
// attempt's latest wake (wake/<attempt>/<wakes so far>). refused says why
// not; closed means never.
func (r *Runtime) wakeKey(issue string, w dbos.WorkflowStatus) (key string, attempt, wakes int, refused string, closed bool) {
	st, _ := r.State(issue)
	attempt = st.Attempt
	switch p, _ := w.Attributes["paused_by"].(string); {
	case p != "":
		refused = issue + ": paused: resume first."
	case w.Status == dbos.WorkflowStatusSuccess || w.Status == dbos.WorkflowStatusCancelled || st.Phase == PhaseClosed:
		return "", attempt, 0, issue + ": closed.", true
	case w.Status != dbos.WorkflowStatusPending && w.Status != dbos.WorkflowStatusEnqueued: // enqueued: recovering after a restart
		refused = issue + ": not waiting."
	case st.Phase == PhaseHeld:
		refused = issue + ": held: !work retry " + issue + "."
	case st.Phase == PhaseAsking:
		refused = issue + ": waiting for the owner's answer."
	case st.Phase != PhaseWorking:
		refused = issue + ": not waiting."
	}
	ws, err := dbos.ListWorkflows(r.ctx, dbos.WithFilterWorkflowIDPrefix(fmt.Sprintf("%s/%d/work/", issue, st.Attempt)))
	if err != nil {
		return "", attempt, 0, or(refused, issue+": "+err.Error()), false
	}
	if refused != "" {
		return "", attempt, len(ws), refused, false
	}
	return fmt.Sprintf("wake/%d/%d", st.Attempt, len(ws)), attempt, len(ws), "", false
}

// Pause is the explicit owner pause: the workflow is cancelled with a
// recorded owner attribute and never resumes by itself.
func (r *Runtime) Pause(issue, by string) error {
	if _, err := dbos.RetrieveWorkflow[State](r.ctx, issue); err != nil {
		return errors.New("not tracked")
	}
	if err := dbos.SetWorkflowAttributes(r.ctx, issue, map[string]any{"paused_by": by, "paused_at": time.Now().UTC().Format(time.RFC3339)}, dbos.WithMergeAttributes()); err != nil {
		return err
	}
	return dbos.CancelWorkflow(r.ctx, issue)
}

// Resume ends an owner pause; the commitment continues from its last step.
func (r *Runtime) Resume(issue string) error {
	ws, err := dbos.ListWorkflows(r.ctx, dbos.WithFilterWorkflowIDs(issue), dbos.WithFilterLoadInput(true))
	if err != nil || len(ws) == 0 {
		return errors.New("not tracked")
	}
	if ws[0].Status != dbos.WorkflowStatusCancelled {
		return errors.New("not paused")
	}
	if err := dbos.SetWorkflowAttributes(r.ctx, issue, map[string]any{"paused_by": nil, "paused_at": nil}, dbos.WithMergeAttributes()); err != nil {
		return err
	}
	// The commitment itself holds no capacity; a pending dispatch child
	// keeps its own resource queue.
	_, err = dbos.ResumeWorkflow[State](r.ctx, issue)
	return err
}

// State reads a commitment's last published state (zero while queued).
func (r *Runtime) State(issue string) (State, error) {
	return dbos.GetEvent[State](r.ctx, issue, stateKey, 20*time.Millisecond)
}

const pageSize = 200

// View is one commitment as listed.
type View struct {
	Issue, Title, Status, Worker string
	State                        State
	PausedBy                     string
	Created                      time.Time // the workflow's creation
	cm                           Commitment
}

// Views lists every commitment, open ones first. It only reads.
func (r *Runtime) Views() ([]View, error) {
	var ws []dbos.WorkflowStatus
	for {
		// Oldest first, page by page: listing never truncates.
		page, err := dbos.ListWorkflows(r.ctx, dbos.WithFilterName(workflowName), dbos.WithFilterLoadInput(true), dbos.WithFilterLimit(pageSize), dbos.WithFilterOffset(len(ws)))
		if err != nil {
			return nil, err
		}
		ws = append(ws, page...)
		if len(page) < pageSize {
			break
		}
	}
	var out []View
	for _, w := range ws {
		v := View{Issue: w.ID, Status: string(w.Status), Created: w.CreatedAt}
		if cm, ok := decodeInput(w.Input); ok {
			v.Title, v.Worker, v.cm = cm.Title, cm.Worker, cm
		}
		if p, ok := w.Attributes["paused_by"].(string); ok && p != "" {
			v.PausedBy = p
		}
		v.State, _ = r.State(w.ID)
		out = append(out, v)
	}
	slices.SortStableFunc(out, func(a, b View) int {
		return boolInt(a.State.Phase == PhaseClosed) - boolInt(b.State.Phase == PhaseClosed)
	})
	return out, nil
}

// TaskRow is one task of the admin export (heimdall sched tasks -json):
// fixed fields only, never a brief, note, evidence, verdict, next step or
// other free text but an open question.
type TaskRow struct {
	ID         string `json:"id"`
	Title      string `json:"title"`  // whitespace collapsed, at most 80 characters
	Origin     string `json:"origin"` // chat | t3 | external
	Phase      string `json:"phase"`  // the published phase, or paused, queued, cancelled, failed
	Since      string `json:"since"`  // RFC3339
	Attempt    int    `json:"attempt"`
	NeedsOwner bool   `json:"needs_owner"` // held, failed or asking: stopped until the owner looks
	NextWake   string `json:"next_wake"`   // RFC3339 or empty; no wake time is published yet
	// The open question, only while the task waits for the owner's answer
	// (owner, 2026-12-23: he answers it on his page): the one free text here.
	Question   string `json:"question,omitempty"`
	QuestionID string `json:"question_id,omitempty"`
}

const (
	exportRows   = 200
	exportClosed = 7 * 24 * time.Hour
	exportTitle  = 80
)

// Export is the task queue for a local admin reader (the scheduler
// control's task_export): every open task and those closed or cancelled
// in the last 7 days, newest since first, at most 200. It only reads.
func (r *Runtime) Export(now time.Time) ([]byte, error) {
	vs, err := r.Views()
	if err != nil {
		return nil, err
	}
	return exportJSON(vs, now), nil
}

// ended is an export phase that will not move again: closed or cancelled.
func ended(phase string) bool { return phase == PhaseClosed || phase == "cancelled" }

func exportJSON(vs []View, now time.Time) []byte {
	rows := []TaskRow{}
	at := map[string]time.Time{}
	for _, v := range vs {
		since := v.State.Since
		if since.IsZero() {
			since = v.Created
		}
		origin := "chat"
		if v.cm.Intake != nil || v.cm.Origin == OriginTrustedT3 {
			origin = "t3"
		} else if v.cm.Origin != "" {
			origin = "external"
		}
		// The same precedence as the human status line.
		phase := v.State.Phase
		switch {
		case phase == PhaseHeld:
		case v.PausedBy != "":
			phase = "paused"
		case v.Status == string(dbos.WorkflowStatusEnqueued):
			phase = "queued"
		case v.Status == string(dbos.WorkflowStatusCancelled):
			phase = "cancelled"
		case v.Status == string(dbos.WorkflowStatusError) || v.Status == string(dbos.WorkflowStatusMaxRecoveryAttemptsExceeded):
			phase = "failed"
		case phase == "":
			phase = "queued" // not started yet: no state published
		}
		if ended(phase) && now.Sub(since) > exportClosed {
			continue
		}
		title := strings.Join(strings.FieldsFunc(v.Title, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }), " ")
		if t := []rune(title); len(t) > exportTitle {
			title = strings.TrimSpace(string(t[:exportTitle]))
		}
		at[v.Issue] = since
		rows = append(rows, TaskRow{ID: v.Issue, Title: title, Origin: origin, Phase: phase, Since: since.UTC().Format(time.RFC3339), Attempt: v.State.Attempt, NeedsOwner: phase == PhaseHeld || phase == PhaseAsking || phase == "failed"})
		if phase == PhaseAsking {
			rows[len(rows)-1].Question, rows[len(rows)-1].QuestionID = v.State.Question, v.State.QuestionID
		}
	}
	newest := func(rows []TaskRow) {
		slices.SortStableFunc(rows, func(a, b TaskRow) int {
			if c := at[b.ID].Compare(at[a.ID]); c != 0 {
				return c
			}
			return strings.Compare(a.ID, b.ID)
		})
	}
	newest(rows)
	if len(rows) > exportRows {
		// Over the cap, closed and cancelled rows go first: an open or
		// held task is never pushed out by recently ended ones.
		var open, closed []TaskRow
		for _, r := range rows {
			if ended(r.Phase) {
				closed = append(closed, r)
			} else {
				open = append(open, r)
			}
		}
		rows = append(open, closed...)[:exportRows]
		newest(rows)
	}
	out, _ := json.Marshal(struct {
		Tasks []TaskRow `json:"tasks"`
	}{rows})
	return out
}

// input reads commitment issue's stored input.
func (r *Runtime) input(issue string) (Commitment, bool) {
	ws, err := dbos.ListWorkflows(r.ctx, dbos.WithFilterWorkflowIDs(issue), dbos.WithFilterName(workflowName), dbos.WithFilterLoadInput(true))
	if err != nil || len(ws) == 0 {
		return Commitment{}, false
	}
	return decodeInput(ws[0].Input)
}

func (r *Runtime) list(c Caller) string {
	all, err := r.Views()
	if err != nil {
		return "Commitments unavailable: " + err.Error()
	}
	var vs []View
	for _, v := range all {
		if v.cm.Intake != nil && v.State.Phase == PhaseClosed {
			continue // a finished T3 request: !work show still has it
		}
		if c.sees(v.cm) {
			vs = append(vs, v)
		}
	}
	if len(vs) == 0 {
		return "No tracked commitments. " + strings.SplitN(usage, "\n", 2)[0]
	}
	var b strings.Builder
	for _, v := range vs {
		fmt.Fprintf(&b, "%s %s — %s\n", v.Issue, v.Title, v.line(c.Private))
	}
	return strings.TrimSpace(b.String())
}

// show is one task in full; its open question only in a private chat.
func (r *Runtime) show(issue string, private bool) string {
	vs, err := r.Views()
	if err != nil {
		return err.Error()
	}
	for _, v := range vs {
		if v.Issue == issue {
			s := v.State
			link := r.linearURL(v.Issue)
			if v.cm.Intake != nil {
				link = "none (T3 thread " + v.cm.Intake.Thread + ", run " + v.cm.Intake.Run + ")"
			}
			out := fmt.Sprintf("%s %s\n%s\nLinear: %s\nworker: %s\nattempt: %d%s\ndispatched run: %s\nevidence: %s\nverdict: %s\nreceipts: %v", v.Issue, v.Title, v.line(private), link, or(v.Worker, "owner-dispatched"), s.Attempt, map[bool]string{true: " (authorized next step)"}[s.Stage == "next"], or(s.Dispatched, "none"), or(s.Evidence, "none"), or(s.Verdict, "none"), s.Receipts)
			if ls := r.childLines(v.Issue); len(ls) > 0 {
				out += "\nT3 children:\n" + strings.Join(ls, "\n")
			}
			return out
		}
	}
	return issue + " is not tracked."
}

// line is the human status: paused, queued, failed and phase are distinct.
// An open question is quoted (on one line) only in a private chat.
func (v View) line(private bool) string {
	question := ""
	if v.State.Phase == PhaseAsking {
		question = "waiting for your answer since " + v.State.Since.Format(time.RFC3339)
		if private {
			question += ": " + strings.Join(strings.Fields(v.State.Question), " ")
		}
	}
	switch {
	case v.State.Phase == PhaseHeld:
		return "held: " + v.State.Blocked + "; next: reconcile, then !work retry or !work close"
	case v.PausedBy != "":
		return strings.TrimSuffix("paused by owner "+v.PausedBy+" (never expires; !work resume); "+question, "; ")
	case v.Status == string(dbos.WorkflowStatusEnqueued):
		return "queued for capacity (kept, not dropped)"
	case v.Status == string(dbos.WorkflowStatusCancelled):
		return "cancelled outside Heimdall; commitment still open in Linear: !work resume"
	case v.Status == string(dbos.WorkflowStatusError) || v.Status == string(dbos.WorkflowStatusMaxRecoveryAttemptsExceeded):
		return "execution failed (" + v.Status + "); commitment still open in Linear; recovery: !work resume"
	}
	if question != "" {
		return question + " (reply to its message)"
	}
	line := fmt.Sprintf("%s since %s; next: %s", v.State.Phase, v.State.Since.Format(time.RFC3339), v.State.Next)
	if v.State.Note != "" {
		line += " (" + v.State.Note + ")"
	}
	return line
}

// decodeInput reads a listed workflow's input: DBOS returns it encoded.
func decodeInput(in any) (Commitment, bool) {
	var cm Commitment
	switch v := in.(type) {
	case Commitment:
		return v, true
	case string:
		return cm, json.Unmarshal([]byte(v), &cm) == nil && cm.Issue != ""
	}
	return cm, false
}

var shaPattern = regexp.MustCompile(`\b[0-9a-f]{40}\b`)

// precheck rejects evidence that cannot be right; it never accepts. Empty
// evidence fails; a git gate needs a full commit SHA that exists in its
// repository. Passing evidence still waits for the owner's verdict.
func precheck(gates []string, evidence string) string {
	if strings.TrimSpace(evidence) == "" {
		return "no evidence"
	}
	for _, g := range gates {
		repo, ok := strings.CutPrefix(g, "git:")
		if !ok {
			return "unknown gate " + g
		}
		sha := shaPattern.FindString(evidence)
		if sha == "" {
			return g + " needs a full 40-character commit SHA in the evidence"
		}
		if err := exec.Command("git", "-C", repo, "cat-file", "-e", sha+"^{commit}").Run(); err != nil {
			return "commit " + sha + " not found in " + repo
		}
	}
	return ""
}

func (r *Runtime) linearURL(issue string) string {
	if r.opt.Linear == "" {
		return issue
	}
	return "https://linear.app/" + r.opt.Linear + "/issue/" + issue
}

func or(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
