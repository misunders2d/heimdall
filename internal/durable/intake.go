package durable

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/misunders2d/heimdall/internal/core"
)

// T3 request intake (owner, 2026-11-10: "all my requests through t3 land
// in a job queue"). A T3 session's prompt-submit and stop hooks call the
// scheduler control (task_intake, task_intake_done) with the thread id, a
// pointer only. The control binds the caller to the owner through the
// trusted T3 lineage. Here the owner check is T3's own record: the
// thread's latest message T3 marks createdBy=user, read through the
// configured T3 CLI, or, when no message carries a mark (T3 v0.1.5), the
// thread's own createdBy=user (see parseIntake). Each owner request
// becomes a tracking-only task
// T3-<n> (no wake, dispatch or message). It closes quietly when its T3 run
// ends completed or cancelled (the stop hook asks for a look), or when a
// newer owner request in the same thread supersedes it. A run that ends
// interrupted or failed makes it an active assistant task carrying the
// request and the thread pointer, under the wake rules, whether the
// request was admitted by a message mark or by the thread's mark only.

// OriginTrustedT3 is the registration source of the trusted T3 launcher.
const OriginTrustedT3 = "trusted T3"

const intakeName = "heimdall.t3intake"

// Intake is a T3 request a commitment follows.
type Intake struct {
	Thread  string `json:"thread"`
	Message string `json:"message,omitempty"` // T3's message id, when its CLI shows one
	Run     string `json:"run"`
	// ByThread: admitted by the thread's createdBy=user mark alone (no
	// message mark); its brief says so (see parseIntake).
	ByThread bool `json:"by_thread,omitempty"`
	// Follow: admitted with T3 tracking (frozen here, never read from config
	// again): it follows later runs, waits for the thread's children, and an
	// active task yields to a newer request in its thread.
	Follow bool `json:"follow,omitempty"`
}

// IntakeThread is a T3 thread as its host CLI shows it.
type IntakeThread struct {
	Title     string         `json:"title,omitempty"`
	Status    string         `json:"status"`
	LatestRun string         `json:"latest_run,omitempty"`
	ActiveRun string         `json:"active_run,omitempty"`
	Project   string         `json:"project,omitempty"`
	Pending   int            `json:"pending,omitempty"`  // requests waiting for an answer in T3
	Children  int            `json:"children,omitempty"` // background tasks still pending (pendingBackgroundTasks; a monitor only when awaited)
	Request   *IntakeMessage `json:"request,omitempty"`  // the latest owner message (see parseIntake)
	Agent     bool           `json:"agent,omitempty"`    // the latest user-role message is not the owner's
	// LastOwner is the latest owner message even when an agent's message
	// followed it (ids only, no text): a followed request is superseded
	// when it is not this one.
	LastOwner *IntakeMessage `json:"last_owner,omitempty"`
}

type IntakeMessage struct {
	ID       string `json:"id,omitempty"`
	Run      string `json:"run"`
	Text     string `json:"text"`
	ByThread bool   `json:"by_thread,omitempty"` // owner's only by the thread's mark
}

// IntakeReader reads a T3 thread for intake, read-only. Implemented by T3
// (the configured CLI); a reader error refuses the intake.
type IntakeReader interface {
	ReadIntake(ctx context.Context, thread string) (IntakeThread, error)
}

// ErrNoCreatedBy: neither the CLI's messages nor the thread carry a
// createdBy=user mark, so no owner request can be told apart; the intake
// is refused, never guessed.
var ErrNoCreatedBy = errors.New("t3 thread show: messages carry no createdBy")

// intakeTimeout bounds one CLI read for intake and tracking (a variable
// for tests). `thread show` of a large thread (about 9,000 items) takes
// about 20 s whatever --messages asks; the read runs in the durable
// probe or tracking step, never in the hook.
var intakeTimeout = 90 * time.Second

// ReadIntake runs `thread show <id> --json --messages 50` and reads the
// thread and the latest owner message. Output is parsed defensively: the
// CLI may print log lines before the JSON object.
func (t T3) ReadIntake(ctx context.Context, thread string) (IntakeThread, error) {
	id, err := t.thread("t3:" + thread)
	if err != nil {
		return IntakeThread{}, err
	}
	tt := t
	if tt.Timeout <= 0 || tt.Timeout > intakeTimeout {
		tt.Timeout = intakeTimeout
	}
	out, err := tt.run(ctx, "", "thread", "show", id, "--json", "--messages", "50")
	if err != nil {
		return IntakeThread{}, fmt.Errorf("t3 thread show: %w", err)
	}
	return parseIntake(out)
}

// parseIntake finds the latest owner request. When any message carries a
// createdBy mark, the marks alone decide: the latest user-role message
// counts only when marked createdBy=user. T3 v0.1.5 marks only the thread:
// with no message mark, the latest user-role message counts when the
// thread itself is createdBy=user (an agent-delegated thread is still
// skipped by its id and title); any other thread is refused.
//
// The thread mode is weaker attribution: an agent's message posted into
// an owner-created thread is taken as the owner's. Such a row is tracking
// only while its run is alive and, like a marked one, is continued under
// the wake rules when the run ends interrupted or failed; its brief tells
// the assistant to read the thread and confirm what was asked first. It
// adds no authority beyond what the T3 turn in the owner's own thread
// already had (same owner, same machine). Delegated threads (mcp:launch:)
// and agent-created threads are still never admitted.
func parseIntake(out []byte) (IntakeThread, error) {
	var v struct {
		Thread *struct {
			Title       string  `json:"title"`
			CreatedBy   string  `json:"createdBy"`
			Status      string  `json:"status"`
			LatestRunID *string `json:"latestRunId"`
			ActiveRunID *string `json:"activeRunId"`
			ProjectID   string  `json:"projectId"`
			Pending     int     `json:"pendingRequestCount"`
			Background  []struct {
				Kind    string `json:"kind"`
				Awaited bool   `json:"awaited"`
			} `json:"pendingBackgroundTasks"`
		} `json:"thread"`
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if !firstObject(out, &v) || v.Thread == nil {
		return IntakeThread{}, errors.New("t3 thread show: unexpected output")
	}
	th := IntakeThread{Title: v.Thread.Title, Status: v.Thread.Status, Project: v.Thread.ProjectID, Pending: v.Thread.Pending}
	for _, b := range v.Thread.Background {
		// A monitor (a pull-request watch) may never end; it counts only
		// when the run waits for it.
		if b.Kind != "monitor" || b.Awaited {
			th.Children++
		}
	}
	if v.Thread.LatestRunID != nil {
		th.LatestRun = *v.Thread.LatestRunID
	}
	if v.Thread.ActiveRunID != nil {
		th.ActiveRun = *v.Thread.ActiveRunID
	}
	str := func(m map[string]json.RawMessage, k string) (string, bool) {
		var s string
		raw, ok := m[k]
		return s, ok && json.Unmarshal(raw, &s) == nil
	}
	marked := false
	for _, m := range v.Messages {
		if _, ok := m["createdBy"]; ok {
			marked = true
		}
	}
	if !marked && len(v.Messages) > 0 {
		if v.Thread.CreatedBy != "user" {
			return IntakeThread{}, ErrNoCreatedBy
		}
		for _, m := range v.Messages {
			if role, _ := str(m, "role"); role == "user" {
				run, _ := str(m, "runId")
				text, _ := str(m, "text")
				th.Request = &IntakeMessage{Run: run, Text: text, ByThread: true}
				th.LastOwner = &IntakeMessage{Run: run, ByThread: true}
			}
		}
		return th, nil
	}
	for _, m := range v.Messages {
		if role, _ := str(m, "role"); role != "user" {
			continue
		}
		by, _ := str(m, "createdBy")
		if by != "user" {
			th.Agent, th.Request = true, nil
			continue
		}
		run, _ := str(m, "runId")
		text, _ := str(m, "text")
		mid, ok := str(m, "id")
		if !ok {
			mid, _ = str(m, "messageId")
		}
		th.Agent, th.Request = false, &IntakeMessage{ID: mid, Run: run, Text: text}
		th.LastOwner = &IntakeMessage{ID: mid, Run: run}
	}
	return th, nil
}

// firstObject decodes the first line-initial JSON object of out that
// decodes into v (log lines may come first, and may hold braces).
func firstObject(out []byte, v any) bool {
	for off := 0; off < len(out); {
		line := out[off:]
		if n := bytes.IndexByte(line, '\n'); n >= 0 {
			line = line[:n+1]
		}
		if bytes.HasPrefix(bytes.TrimLeft(line, " \t"), []byte("{")) {
			if json.NewDecoder(bytes.NewReader(out[off:])).Decode(v) == nil {
				return true
			}
		}
		off += len(line)
	}
	return false
}

// validThread is a T3 thread id as a pointer: no flags, spaces or control
// characters. Agent-delegated threads (mcp:launch:*) are skipped by the
// caller: that is a filter, never identity.
func validThread(id string) bool {
	if id == "" || len(id) > 128 || strings.HasPrefix(id, "-") {
		return false
	}
	for _, r := range id {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

// Delegated reports an agent-delegated T3 thread, which intake skips.
func Delegated(thread string) bool { return strings.HasPrefix(thread, "mcp:launch:") }

type intakeProbe struct {
	Thread     string         `json:"thread"`
	Creator    string         `json:"creator"`
	Owner      core.Principal `json:"owner"`
	Route      core.ConvKey   `json:"route"`
	Private    bool           `json:"private,omitempty"`
	OAuthActor string         `json:"oauth_actor,omitempty"`
	OAuthInst  string         `json:"oauth_installation,omitempty"`
	Follow     bool           `json:"follow,omitempty"` // T3 tracking at the hook (frozen in the probe's input)
	// Reconcile: started by the startup reconcile, not by a hook. Only a
	// request with T3's own per-message createdBy=user mark is admitted:
	// without the hook's timing, the thread's mark alone (which an agent's
	// report back into the thread also carries) is too weak.
	Reconcile bool `json:"reconcile,omitempty"`
}

// intake answers task_intake at once and leaves the T3 read to a durable
// probe workflow, so a slow CLI never outlives the hook or holds the
// control.
func (r *Runtime) intake(c Caller, thread string) (string, bool) {
	if c.Origin != OriginTrustedT3 || !c.Live || c.Role != core.RoleOwner {
		return "T3 intake is only for the trusted T3 hooks of the owner.", false
	}
	if !validThread(thread) {
		return "Not a T3 thread id.", false
	}
	if Delegated(thread) {
		return "Delegated T3 thread: not an owner request.", false
	}
	if _, ok := r.opt.Observer.(IntakeReader); !ok {
		r.opt.Log.Printf("durable: T3 intake refused: no T3 CLI configured (thread %s)", thread)
		return "T3 intake is not configured here.", false
	}
	in := intakeProbe{Thread: thread, Creator: c.Principal.Key(), Owner: c.Principal, Route: c.Conv, Private: c.Private, OAuthActor: c.OAuthActor, OAuthInst: c.OAuthInstallation, Follow: r.opt.T3Tracking}
	id := "t3intake/" + thread + "/" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if _, err := dbos.RunWorkflow(r.ctx, r.probe, in, dbos.WithWorkflowID(id)); err != nil {
		r.opt.Log.Printf("durable: T3 intake not started (thread %s): %v", thread, err)
		return "T3 intake unavailable.", false
	}
	return "T3 request noted.", false
}

// intakeRetries: the prompt-submit hook may run before T3 shows the new
// message; the probe reads again a few times (1, 2, 4, 8 s).
const intakeRetries = 4

var intakePause = time.Second

type intakeRead struct {
	Th   IntakeThread `json:"th"`
	Err  string       `json:"err,omitempty"`
	Kind string       `json:"kind,omitempty"` // why it was refused: cli, created_by
}

// probe reads the thread once the control has answered, and admits the
// latest owner request (see parseIntake) as T3-<n>, once per T3 message and
// run. Anything it cannot verify is refused with one metadata-only log
// line, never a task.
func (r *Runtime) probe(ctx dbos.Context, in intakeProbe) (string, error) {
	rd, ok := r.opt.Observer.(IntakeReader)
	if !ok {
		return "no reader", nil
	}
	self, err := dbos.GetWorkflowID(ctx)
	if err != nil {
		return "", err
	}
	for i := 0; ; i++ {
		got, err := dbos.RunAsStep(ctx, func(sctx context.Context) (intakeRead, error) {
			th, err := rd.ReadIntake(sctx, in.Thread)
			switch {
			case errors.Is(err, ErrNoCreatedBy):
				return intakeRead{Err: err.Error(), Kind: "created_by"}, nil
			case err != nil:
				return intakeRead{Err: err.Error(), Kind: "cli"}, nil
			}
			return intakeRead{Th: th}, nil
		}, dbos.WithStepName("intake-read"))
		if err != nil {
			return "", err
		}
		switch {
		case got.Err != "":
			r.opt.Log.Printf("durable: T3 intake refused (%s), thread %s", got.Kind, in.Thread)
			return "refused: " + got.Kind, nil
		case Delegated(got.Th.Title):
			return "delegated", nil
		case got.Th.Agent:
			return "not the owner's message", nil // an agent's prompt: nothing to track
		case in.Reconcile && got.Th.Request != nil && got.Th.Request.ByThread:
			return "refused: reconcile needs a message mark", nil
		case got.Th.Request == nil || got.Th.Request.Run == "":
			if i < intakeRetries {
				break
			}
			r.opt.Log.Printf("durable: T3 intake refused (no owner message), thread %s", in.Thread)
			return "refused: no owner message", nil
		default:
			m := got.Th.Request
			current := m.Run == got.Th.ActiveRun || m.Run == got.Th.LatestRun
			out, err := dbos.RunAsStep(ctx, func(sctx context.Context) (string, error) {
				if !current {
					return "", nil
				}
				if in.Reconcile && !r.stillT3Owner(sctx, in) {
					// Asked again before commit: the binding is the live one.
					r.opt.Log.Printf("durable: T3 intake refused (owner binding changed), thread %s", in.Thread)
					return "refused: not the current trusted T3 owner", nil
				}
				return r.admitIntake(in, *m, got.Th.Project, self)
			}, dbos.WithStepName("intake-admit"))
			if err != nil {
				return "", err
			}
			if out != "" {
				return out, nil
			}
			if i >= intakeRetries {
				return "nothing new", nil
			}
		}
		if _, err := dbos.Sleep(ctx, intakePause<<i); err != nil {
			return "", err
		}
	}
}

// admitIntake numbers the request (one row per thread, T3 message and run;
// a re-executed step of the same probe gets its own row back), admits
// T3-<n> and supersedes the thread's older intakes. "" means the request
// was already taken by another probe (nothing new yet).
func (r *Runtime) admitIntake(in intakeProbe, m IntakeMessage, project, probe string) (string, error) {
	// Look up, then insert, in one (immediate) transaction: a refused
	// insert would still use up an AUTOINCREMENT number.
	tx, err := r.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var n int64
	var owner string
	err = tx.QueryRow(`SELECT n,probe FROM heimdall_t3_intakes WHERE thread=? AND message=? AND run=?`, in.Thread, m.ID, m.Run).Scan(&n, &owner)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		res, err := tx.Exec(`INSERT INTO heimdall_t3_intakes(thread,message,run,creator,probe,at,project) VALUES(?,?,?,?,?,?,?)`, in.Thread, m.ID, m.Run, in.Creator, probe, time.Now().UnixMilli(), project)
		if err != nil {
			return "", err
		}
		if n, err = res.LastInsertId(); err != nil {
			return "", err
		}
		owner = probe
	case err != nil:
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if owner != probe {
		return "", nil
	}
	issue := fmt.Sprintf("T3-%d", n)
	text := strings.Join(strings.Fields(m.Text), " ")
	cm := Commitment{Issue: issue, Title: or(clip(text, 80), "T3 request"), Creator: in.Creator, Owner: in.Owner, OAuthActor: in.OAuthActor, OAuthInstallation: in.OAuthInst,
		Route: in.Route, Private: in.Private, Resource: defaultRes, Origin: OriginTrustedT3, Intake: &Intake{Thread: in.Thread, Message: m.ID, Run: m.Run, ByThread: m.ByThread, Follow: in.Follow},
		Brief: fmt.Sprintf("%s: the owner's request in T3 thread %s (run %s): %s", issue, in.Thread, m.Run, clip(m.Text, 4000))}
	if m.ByThread {
		cm.Brief += "\n" + byThreadNote
	}
	if _, err := r.Admit(cm); err != nil {
		return "", err
	}
	rows, err := r.db.Query(`SELECT n FROM heimdall_t3_intakes WHERE thread=? AND n<? ORDER BY n DESC LIMIT 20`, in.Thread, n)
	if err != nil {
		return "", err
	}
	var older []int64
	for rows.Next() {
		var o int64
		if rows.Scan(&o) == nil {
			older = append(older, o)
		}
	}
	rows.Close()
	for _, o := range older {
		// Only a tracking intake acts on it; an active task ignores it.
		ev := Event{Kind: "supersede", By: in.Creator}
		if m.ByThread {
			ev.Note = byThreadOnly // too weak to stop an active task (yields)
		}
		_ = dbos.Send(r.ctx, fmt.Sprintf("T3-%d", o), ev, topic, dbos.WithIdempotencyKey(fmt.Sprintf("supersede/T3-%d/%s", o, issue)))
	}
	return "admitted " + issue, nil
}

// byThreadOnly marks a supersede from a request admitted by the thread's
// mark only.
const byThreadOnly = "by_thread"

// byThreadNote is the brief's attribution sentence for a request admitted
// by the thread's mark only.
const byThreadNote = "T3 does not mark who wrote this message; it is the latest request in a thread the owner created. Read the thread first and confirm what was asked before acting."

// intakeDone (the stop hook) asks the thread's latest intakes of this
// creator to look at their run now; only a tracking intake acts, and only
// on what the T3 CLI shows. It never closes another creator's task or a
// task that is not an intake.
func (r *Runtime) intakeDone(c Caller, thread string) (string, bool) {
	if c.Origin != OriginTrustedT3 || !c.Live || c.Role != core.RoleOwner {
		return "T3 intake is only for the trusted T3 hooks of the owner.", false
	}
	if !validThread(thread) {
		return "Not a T3 thread id.", false
	}
	rows, err := r.db.Query(`SELECT n FROM heimdall_t3_intakes WHERE thread=? AND creator=? ORDER BY n DESC LIMIT 5`, thread, c.Principal.Key())
	if err != nil {
		return "T3 intake unavailable.", false
	}
	var ns []int64
	for rows.Next() {
		var n int64
		if rows.Scan(&n) == nil {
			ns = append(ns, n)
		}
	}
	rows.Close()
	key := strconv.FormatInt(time.Now().UnixNano(), 36)
	for _, n := range ns {
		_ = dbos.Send(r.ctx, fmt.Sprintf("T3-%d", n), Event{Kind: "intake_done", By: c.Principal.Key()}, topic, dbos.WithIdempotencyKey("intake_done/"+key+fmt.Sprintf("/%d", n)))
	}
	return "T3 run end noted.", false
}

// track follows an intake's T3 run (tracking phase): nothing is woken,
// dispatched or sent. It closes quietly when the run ends completed,
// cancelled or rolled back, when a later run follows in the thread, or
// when superseded; done=false with no error means the run ended
// interrupted or failed and the request becomes an active task (also for
// a request admitted by the thread's mark only).
func (r *Runtime) track(ctx dbos.Context, w *run) (done bool, err error) {
	in := w.c.Intake
	rd, _ := r.opt.Observer.(IntakeReader)
	if err := r.publish(ctx, w, PhaseTracking, "follows the owner's T3 run "+in.Run+" in "+in.Thread+"; closes quietly when it ends"); err != nil {
		return false, err
	}
	poll := r.opt.Observe
	followed := in.Run // the thread's run follow is on; in.Run stays the admitted one
	for {
		ev, ok, err := r.next(ctx, w, poll)
		if err != nil {
			return false, err
		}
		if ok {
			switch ev.Kind {
			case "close":
				return false, closed{ev}
			case "supersede":
				return true, r.quiet(ctx, w, supersededWhy)
			case "intake_done":
				poll = r.opt.Observe
			default:
				continue
			}
		} else {
			poll = min(poll*2, 10*time.Minute)
		}
		if rd == nil {
			continue
		}
		got, err := dbos.RunAsStep(ctx, func(sctx context.Context) (intakeRead, error) {
			th, err := rd.ReadIntake(sctx, in.Thread)
			if err != nil {
				return intakeRead{Err: clip(err.Error(), 200)}, nil
			}
			return intakeRead{Th: th}, nil
		}, dbos.WithStepName("intake-watch"))
		if err != nil {
			return false, err
		}
		note := ""
		if got.Err != "" {
			note = "T3 unreadable: " + got.Err
		}
		if note != w.st.Note {
			w.st.Note = note
			if err := r.publish(ctx, w, w.st.Phase, w.st.Next); err != nil {
				return false, err
			}
		}
		th := got.Th
		if in.Follow && got.Err == "" {
			if done, act, err := r.follow(ctx, w, th, &followed); act || err != nil {
				return done, err
			}
			continue
		}
		switch {
		case got.Err != "", th.ActiveRun == in.Run:
			continue
		case th.LatestRun != in.Run:
			return true, r.quiet(ctx, w, "a later run followed in the T3 thread")
		case slices.Contains([]string{"completed", "cancelled", "rolled_back"}, th.Status):
			return true, r.quiet(ctx, w, "finished in T3 ("+th.Status+")")
		case th.Status == "failed" || th.Status == "interrupted":
			w.c.Brief += fmt.Sprintf("\nIts T3 run %s ended %s before finishing, so part of it may already be done: read the thread first, do not repeat what was done, then finish the request.", in.Run, th.Status)
			w.st.Note = ""
			return false, nil
		}
	}
}

// supersededWhy is the verdict of a request a newer one replaced.
const supersededWhy = "superseded by a newer request in the same T3 thread"

// follow is track's step for an intake admitted with T3 tracking: it
// follows the thread's later runs (an agent's report back, a queued
// message) instead of closing on them, and closes quietly only when the
// thread is idle (no active run, no pending request) with no pending
// children and its last run completed, was cancelled or rolled back. A
// last run that failed or was interrupted makes the request an active task.
// A newer owner request in the thread supersedes it at once, quietly: a
// later run is never charged to an older request (the newer one has its
// own intake). Without T3's per-message marks every user-role message
// counts as the owner's, so there only the admitted run itself can make
// the request active. Any status it does not know keeps tracking.
// act=false: keep tracking. *followed is the run followed now.
func (r *Runtime) follow(ctx dbos.Context, w *run, th IntakeThread, followed *string) (done, act bool, err error) {
	in := w.c.Intake
	if last := or2(th.LastOwner, th.Request); last != nil && !in.same(last) {
		return true, true, r.quiet(ctx, w, supersededWhy)
	}
	if run := or(th.ActiveRun, th.LatestRun); run != "" && run != *followed {
		*followed = run // deterministic on replay: from the recorded read
		if err := r.publish(ctx, w, PhaseTracking, "follows the owner's T3 thread "+in.Thread+" (now run "+run+"); closes quietly when it and its children finish"); err != nil {
			return false, true, err
		}
	}
	if th.ActiveRun != "" || th.Pending > 0 {
		return false, false, nil
	}
	if th.Children > 0 {
		if note := fmt.Sprintf("waiting on %d pending T3 child task(s)", th.Children); note != w.st.Note {
			w.st.Note = note
			if err := r.publish(ctx, w, w.st.Phase, w.st.Next); err != nil {
				return false, true, err
			}
		}
		return false, false, nil
	}
	switch th.Status {
	case "completed", "cancelled", "rolled_back":
		return true, true, r.quiet(ctx, w, "finished in T3 ("+th.Status+")")
	case "failed", "interrupted":
		w.c.Brief += fmt.Sprintf("\nIts T3 run %s ended %s before finishing, so part of it may already be done: read the thread first, do not repeat what was done, then finish the request.", *followed, th.Status)
		w.st.Note = ""
		return false, true, nil
	}
	return false, false, nil
}

// same reports whether m is the admitted request: by T3's message id when
// either has one, else by its run.
func (in *Intake) same(m *IntakeMessage) bool {
	if in.Message != "" || m.ID != "" {
		return m.ID == in.Message
	}
	return m.Run == in.Run
}

func or2(a, b *IntakeMessage) *IntakeMessage {
	if a != nil {
		return a
	}
	return b
}

// yield closes an active T3 request that a newer owner request in its
// thread replaced, with one line to the owner (its wakes stop).
func (r *Runtime) yield(ctx dbos.Context, w *run) (State, error) {
	w.st.Verdict, w.st.Note = "superseded by a newer request in the same T3 thread", ""
	title := clip(strings.Join(strings.Fields(w.c.Title), " "), 80)
	text := fmt.Sprintf("Task \"%s\" (%s) stopped: a newer request in the same T3 thread replaced it. — heimdall", title, w.c.Issue)
	if err := r.send(ctx, w, "superseded", text, "", false); err != nil {
		return w.st, err
	}
	return w.st, r.publish(ctx, w, PhaseClosed, "none: superseded by a newer T3 request")
}

// quiet closes an intake without any message.
func (r *Runtime) quiet(ctx dbos.Context, w *run, why string) error {
	w.st.Verdict, w.st.Note = why, ""
	return r.publish(ctx, w, PhaseClosed, "none: "+why)
}

// SetIntakePause sets the probe's first re-read pause and returns the
// restore (tests in other packages; set before Open).
func SetIntakePause(d time.Duration) (restore func()) {
	old := intakePause
	intakePause = d
	return func() { intakePause = old }
}
