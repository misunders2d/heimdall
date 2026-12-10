package durable

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/store"
)

// sentRow is one stored reply and where it goes.
type sentRow struct {
	text, chat, thread, replyTo, state string
	ownerTag                           bool
	failover, privateTo                string
}

func rowsOf(t *testing.T, dir, needle string) (out []sentRow) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "heimdall.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT text,chat,thread,reply_to,state,extra FROM outbound ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var r sentRow
		var extra string
		var x struct {
			SlackOwnerTag bool   `json:"slack_owner_tag"`
			Failover      string `json:"failover"`
			PrivateTo     string `json:"private_to"`
		}
		if err := rows.Scan(&r.text, &r.chat, &r.thread, &r.replyTo, &r.state, &extra); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal([]byte(extra), &x)
		if r.ownerTag, r.failover, r.privateTo = x.SlackOwnerTag, x.Failover, x.PrivateTo; strings.Contains(r.text, needle) {
			out = append(out, r)
		}
	}
	return out
}

// A commitment admitted outside the owner's private chat (the owner's Slack
// bot tag in a colleague's DM included), by !work add or the task tool,
// sends every notice to the owner's private chat: never to the chat it was
// admitted in, and never with that chat's reply target or owner tag.
func TestNoticesOfSharedChatsGoToTheOwnersDM(t *testing.T) {
	e := open(t, t.TempDir(), Options{})
	defer e.close()
	tagged := owner
	tagged.Conv.Thread, tagged.MsgID, tagged.SlackOwnerTag = "9.9", "mtag", true
	if r := e.rt.Command(tagged, "add MEL-31 Tagged"); !strings.Contains(r, "Tracking MEL-31") {
		t.Fatal(r)
	}
	if r, ok := e.rt.Task(tagged, "add", "MEL-32", "From the task tool", "req-32"); !ok {
		t.Fatal(r)
	}
	if r := e.cmdAs("mplain", "add MEL-33 Plain"); !strings.Contains(r, "Tracking MEL-33") {
		t.Fatal(r)
	}
	for _, issue := range []string{"MEL-31", "MEL-32", "MEL-33"} {
		c := owner
		if issue != "MEL-33" {
			c = tagged
		}
		e.phase(issue, PhaseWorking, 1)
		c.MsgID = "r" + issue
		e.rt.Command(c, "report "+issue+" done")
		e.phase(issue, PhaseReported, 1)
		c.MsgID = "a" + issue
		e.rt.Command(c, "accept "+issue)
		e.phase(issue, PhaseClosed, 1)
		rows := rowsOf(t, e.dir, issue)
		if len(rows) != 2 {
			t.Fatalf("%s notices %+v", issue, rows)
		}
		for _, r := range rows {
			if r.chat != ownerDM.Chat || r.thread != "" || r.replyTo != "" || r.ownerTag || r.failover != owner.Principal.Key() || r.privateTo != owner.Principal.Key() || r.state != store.OutSent {
				t.Fatalf("%s notice %+v", issue, r)
			}
		}
		if cm, ok := e.rt.input(issue); !ok || cm.Route != c.Conv || cm.Notify != ownerDM {
			t.Fatalf("%s: route %s, notify %s", issue, cm.Route, cm.Notify)
		}
	}
	// Admitted in private: its own chat, in answer to the message.
	private := owner
	private.Conv.Chat, private.Private, private.MsgID = "dm", true, "mp"
	e.rt.Command(private, "add MEL-34 Private")
	e.phase("MEL-34", PhaseWorking, 1)
	private.MsgID = "rp"
	e.rt.Command(private, "report MEL-34 done")
	e.phase("MEL-34", PhaseReported, 1)
	if rows := rowsOf(t, e.dir, "MEL-34"); len(rows) != 1 || rows[0].chat != "dm" || rows[0].replyTo != "mp" || rows[0].privateTo != owner.Principal.Key() {
		t.Fatalf("private notices %+v", rows)
	}
}

// homeless is an outbox whose owner never wrote to the bot privately.
type homeless struct{ *crashOutbox }

func (homeless) OwnerDM(core.Principal) (core.ConvKey, error) {
	return core.ConvKey{}, errors.New("no verified private chat")
}

// Without a private chat to send notices to, a shared-chat task is refused
// visibly, and nothing is tracked.
func TestSharedChatTaskNeedsAPrivateChat(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "o.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e := open(t, t.TempDir(), Options{Outbox: homeless{&crashOutbox{st: st}}})
	defer e.close()
	if r := e.cmd("add MEL-35 Nowhere"); !strings.Contains(r, "not tracked") || !strings.Contains(r, "Message me privately once") {
		t.Fatal(r)
	}
	if r, ok := e.rt.Task(owner, "add", "MEL-35", "Nowhere", "req-35"); ok || !strings.Contains(r, "not tracked") {
		t.Fatal(r)
	}
	if _, ok := e.rt.input("MEL-35"); ok {
		t.Fatal("tracked anyway")
	}
	private := owner
	private.Private = true
	if r := e.rt.Command(private, "add MEL-35 Nowhere"); !strings.Contains(r, "Tracking MEL-35") {
		t.Fatal(r)
	}
}

// old is a commitment as admitted before notices had a route of their own:
// its stored input has neither of the new fields.
func old(issue string) Commitment {
	return Commitment{Issue: issue, Title: "Old", Brief: issue + ": Old", Creator: owner.Principal.Key(), Owner: owner.Principal,
		Route: core.ConvKey{Interface: "test", Chat: "colleague", Thread: "5.5"}, SlackOwnerTag: true, ReplyTo: "m5", Resource: defaultRes}
}

// A commitment from before this change replays unchanged across a restart:
// same route, reply target and owner tag, nothing sent twice.
func TestOldCommitmentReplaysUnchanged(t *testing.T) {
	cm := old("MEL-36")
	if b, _ := json.Marshal(cm); strings.Contains(string(b), "notify") || strings.Contains(string(b), "hold_alert") {
		t.Fatalf("old input changed shape: %s", b)
	}
	dir := t.TempDir()
	e := open(t, dir, Options{})
	if _, err := e.rt.Admit(cm); err != nil {
		t.Fatal(err)
	}
	e.phase("MEL-36", PhaseWorking, 1)
	if err := e.rt.Signal("MEL-36", Event{Kind: "report", By: "owner", Evidence: "done"}, "k1"); err != nil {
		t.Fatal(err)
	}
	e.phase("MEL-36", PhaseReported, 1)
	e.close()

	e = open(t, dir, Options{})
	defer e.close()
	// Added again elsewhere: still the same commitment.
	if r := e.cmd("add MEL-36 Again"); !strings.Contains(r, "already tracked") {
		t.Fatal(r)
	}
	if err := e.rt.Signal("MEL-36", Event{Kind: "accept", By: "owner"}, "k2"); err != nil {
		t.Fatal(err)
	}
	e.phase("MEL-36", PhaseClosed, 1)
	rows := rowsOf(t, dir, "MEL-36")
	if len(rows) != 2 {
		t.Fatalf("notices %+v", rows)
	}
	for _, r := range rows {
		if r.chat != "colleague" || r.thread != "5.5" || r.replyTo != "m5" || !r.ownerTag || r.privateTo != "" || r.state != store.OutSent {
			t.Fatalf("notice %+v", r)
		}
	}
}

// A notice whose chat is gone, of a running commitment from before this
// change, closes its task cleanly once the private copy is delivered.
func TestFailedOverNoticeClosesTheTask(t *testing.T) {
	chatMode.Store("colleague", "failover")
	defer chatMode.Delete("colleague")
	e := open(t, t.TempDir(), Options{})
	defer e.close()
	if _, err := e.rt.Admit(old("MEL-37")); err != nil {
		t.Fatal(err)
	}
	e.phase("MEL-37", PhaseWorking, 1)
	_ = e.rt.Signal("MEL-37", Event{Kind: "report", By: "owner", Evidence: "done"}, "k1")
	e.phase("MEL-37", PhaseReported, 1)
	_ = e.rt.Signal("MEL-37", Event{Kind: "accept", By: "owner"}, "k2")
	e.phase("MEL-37", PhaseClosed, 1)
	var states []string
	for _, r := range rowsOf(t, e.dir, "MEL-37") {
		states = append(states, r.chat+" "+r.state)
	}
	if !slices.Equal(states, []string{"colleague failed", "dm-owner sent", "colleague failed", "dm-owner sent"}) {
		t.Fatalf("%q", states)
	}
}

// A notice whose link to a private copy is malformed is a failed notice: its
// task is held visibly, at once, never stuck in technical retries.
func TestMalformedCopyLinkHoldsTheTask(t *testing.T) {
	chatMode.Store("colleague", "badlink")
	defer chatMode.Delete("colleague")
	e := open(t, t.TempDir(), Options{})
	defer e.close()
	if _, err := e.rt.Admit(old("MEL-38")); err != nil {
		t.Fatal(err)
	}
	e.phase("MEL-38", PhaseWorking, 1)
	_ = e.rt.Signal("MEL-38", Event{Kind: "report", By: "owner", Evidence: "done"}, "k1")
	e.phase("MEL-38", PhaseReported, 1)
	_ = e.rt.Signal("MEL-38", Event{Kind: "accept", By: "owner"}, "k2")
	e.held("MEL-38", "invalid private copy link")
}

// watchWork is a Slack watch task of one channel.
func watchWork(n string, chat string, alert bool) Commitment {
	issue := "SLACK-" + strings.Repeat("0", 32-len(n)) + n
	watch := core.SlackWatch{Mode: core.SlackWatchWork, Rule: "Answer", Revision: 1}
	return Commitment{Issue: issue, Title: "Watch", Brief: "Watch", Creator: owner.Principal.Key(), Owner: owner.Principal, Resource: defaultRes,
		Route:     core.ConvKey{Interface: "test", Chat: chat, Thread: n + ".1"},
		SlackWork: &core.SlackWork{Requester: owner.Principal, Rule: watch.Rule, Watch: watch, MessageTS: n + ".1"}, HoldAlert: alert}
}

// wakes answers every wake of a watch task alike.
func wakes(res WorkResult) *planAssistant {
	return &planAssistant{def: func(string) WorkResult { res.Turn = 1; return res }}
}

func (e *env) stepNames(issue string) (names []string) {
	e.t.Helper()
	steps, err := dbos.GetWorkflowSteps(e.rt.ctx, issue)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, s := range steps {
		names = append(names, s.StepName)
	}
	return names
}

// Held Slack watch tasks alert the owner privately, one line per channel
// and day whatever the number of tasks, retries and restarts.
func TestHeldWatchTasksAlertOncePerChannel(t *testing.T) {
	dir := t.TempDir()
	a := wakes(WorkResult{Held: "the harness asked for a native approval", Class: WakeApproval})
	e := open(t, dir, Options{Assistant: a, Silence: -1})
	admit := func(cm Commitment) string {
		t.Helper()
		if _, err := e.rt.Admit(cm); err != nil {
			t.Fatal(err)
		}
		e.held(cm.Issue, "approval")
		return cm.Issue
	}
	alerts := func(want ...string) {
		t.Helper()
		var got []string
		waitFor(t, 10*time.Second, "alerts", func() bool { return len(outbound(t, dir, "Slack watch task")) >= len(want) })
		time.Sleep(200 * time.Millisecond)
		for _, r := range rowsOf(t, dir, "Slack watch task") {
			if r.chat != ownerDM.Chat || r.thread != "" || r.ownerTag || r.privateTo != owner.Principal.Key() || strings.Contains(r.text, "\n") {
				t.Fatalf("alert %+v", r)
			}
			got = append(got, strings.Fields(strings.SplitAfter(r.text, " in ")[1])[0])
		}
		if !slices.Equal(got, want) {
			t.Fatalf("alerts for %q, want %q", got, want)
		}
	}
	first := admit(watchWork("1", "C1", true))
	alerts("C1")
	if r := rowsOf(t, dir, first); len(r) != 1 || !strings.Contains(r[0].text, `it asked for an approval. Reply "!work retry `+first+`"`) {
		t.Fatalf("alert %+v", r)
	}
	admit(watchWork("2", "C1", true)) // same channel, another thread
	alerts("C1")
	admit(watchWork("3", "C2", true))
	alerts("C1", "C2")

	e.close()
	e = open(t, dir, Options{Assistant: a, Silence: -1})
	defer e.close()
	if err := e.rt.Signal(first, Event{Kind: "retry", By: "owner"}, "k1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, "held again", func() bool {
		n := 0
		for _, s := range e.stepNames(first) {
			if s == "hold-alert" {
				n++
			}
		}
		return n == 2
	})
	alerts("C1", "C2")
}

// A watch reply that cannot be delivered holds its task with an alert; one
// the owner stopped is held without.
func TestHeldWatchAlertCauses(t *testing.T) {
	chatMode.Store("Cgone", "fail")
	defer chatMode.Delete("Cgone")
	a := &planAssistant{}
	gone, stopped := watchWork("4", "Cgone", true), watchWork("5", "Cstop", true)
	a.plan = map[string]WorkResult{
		gone.Issue + "/1/work/1":    {Turn: 1, Report: "the answer"},
		stopped.Issue + "/1/work/1": {Turn: 2, Held: "stopped", Class: WakeStopped},
	}
	e := open(t, t.TempDir(), Options{Assistant: a, Silence: -1})
	defer e.close()
	for _, cm := range []Commitment{gone, stopped} {
		if _, err := e.rt.Admit(cm); err != nil {
			t.Fatal(err)
		}
	}
	e.held(stopped.Issue, "stopped")
	e.held(gone.Issue, "chat not found")
	waitFor(t, 10*time.Second, "alert", func() bool { return len(outbound(t, e.dir, "its reply could not be delivered")) == 1 })
	time.Sleep(200 * time.Millisecond)
	if got := outbound(t, e.dir, "Slack watch task"); len(got) != 1 {
		t.Fatalf("alerts %q", got)
	}
	for _, r := range rowsOf(t, e.dir, "the answer") {
		if r.chat != "Cgone" || r.failover != "" {
			t.Fatalf("a watch reply may fail over: %+v", r)
		}
	}
}

// A watch task admitted before the alert existed keeps its history: no
// alert step, held silently, and it recovers and retries after a restart.
func TestOldWatchTaskReplaysUnchanged(t *testing.T) {
	dir := t.TempDir()
	a := wakes(WorkResult{Held: "approval", Class: WakeApproval})
	e := open(t, dir, Options{Assistant: a, Silence: -1})
	cm := watchWork("6", "C1", false)
	if _, err := e.rt.Admit(cm); err != nil {
		t.Fatal(err)
	}
	e.held(cm.Issue, "approval")
	time.Sleep(200 * time.Millisecond)
	before := e.stepNames(cm.Issue)
	if n := len(before) - 1; n > 0 && before[n] == "DBOS.sleep" {
		before = before[:n] // the open wait for an event, completed later
	}
	e.close()

	e = open(t, dir, Options{Assistant: a, Silence: -1})
	defer e.close()
	if err := e.rt.Signal(cm.Issue, Event{Kind: "retry", By: "owner"}, "k1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, "second wake", func() bool { return len(a.seen(cm.Issue+"/1/work/")) == 2 })
	e.held(cm.Issue, "approval")
	after := e.stepNames(cm.Issue)
	if len(after) <= len(before) || !slices.Equal(after[:len(before)], before) || slices.Contains(after, "hold-alert") {
		t.Fatalf("history changed:\n%q\n%q", before, after)
	}
	if got := outbound(t, dir, "Slack watch task"); len(got) != 0 {
		t.Fatalf("alerts %q", got)
	}
}
