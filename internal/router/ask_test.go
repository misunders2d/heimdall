package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/durable"
	"github.com/misunders2d/heimdall/internal/fakeharness"
	"github.com/misunders2d/heimdall/internal/harness"
	"github.com/misunders2d/heimdall/internal/scheduler"
	"github.com/misunders2d/heimdall/internal/store"
)

// ASK alone on the first line, then the question, is a wake answer: the
// question is kept as written. An empty, oversized or badly placed one is
// malformed.
func TestParseWorkAsk(t *testing.T) {
	for in, want := range map[string]string{
		"ASK\nShip it on Friday?":           "work ask: Ship it on Friday?",
		"**ASK**\n\nBlue or red?\n- blue\n": "work ask: Blue or red?\n- blue",
		"ASK":                               "malformed answer: ",
		"ASK \n \n":                         "malformed answer: ",
		"ASK Ship it on Friday?":            "malformed answer: ",
		"ASK now\nShip it?":                 "malformed answer: ",
		"Ship it?\nASK":                     "malformed answer: ",
		"ASK\n" + strings.Repeat("я", 1500): "work ask: " + strings.Repeat("я", 1500),
		"ASK\n" + strings.Repeat("я", 1501): "malformed answer: ",
	} {
		if got := parseWork(in); got != want && !(want == "malformed answer: " && strings.HasPrefix(got, want)) {
			t.Errorf("%.40q: want %.60q, got %.60q", in, want, got)
		}
	}
}

// put sends in, live and with a new message ID.
func (e *env) put(in core.Inbound) string {
	e.t.Helper()
	in.MsgID, in.Origin = fmt.Sprintf("m%d", e.seq.Add(1)), core.OriginLive
	select {
	case e.f.in <- in:
	case <-time.After(5 * time.Second):
		e.t.Fatal("interface did not accept")
	}
	return in.MsgID
}

// asked waits for a task's question and returns its platform message.
func (e *env) asked(chat, question string) string {
	e.t.Helper()
	return fmt.Sprint("p", e.replyIn(chat, question, "Just reply to this message. — heimdall").ID)
}

// wakePrompts are the wakes of issue the harness got, in order.
func wakePrompts(t *testing.T, e *env, issue string) (out []string) {
	t.Helper()
	for _, in := range fakeharness.Inputs(e.state) {
		if strings.Contains(in.Text+in.Context, "Goal: "+issue+": ") {
			out = append(out, in.Text+in.Context)
		}
	}
	return out
}

// A task's question goes to its owner's private chat; only that owner's
// plain reply to that very message answers it: word for word, once, with a
// short acknowledgement and no chat turn. Everything else there keeps its
// usual meaning, and a reply to an answered or closed question is ordinary
// chat again.
func TestAskAnsweredByReply(t *testing.T) {
	e, rt := workEnv(t, false, true)
	boss := core.Principal{Platform: "fake", ID: "owner", Name: "owner"}
	dm := core.ConvKey{Interface: "fake", Chat: "dm-owner"}
	msg := func(from core.Principal, conv core.ConvKey, text, replyTo string) core.Inbound {
		return core.Inbound{Conv: conv, From: from, Text: text, Private: true, ReplyToBot: replyTo}
	}
	// Every wake asks; the question is the title's.
	e.put(msg(boss, dm, "!work add MEL-600 Pick a color "+say("ASK\nBlue or red?"), ""))
	first := e.asked("dm-owner", "Blue or red?")
	st := phase(t, rt, "MEL-600", durable.PhaseAsking)
	if st.Question != "Blue or red?" || len(wakePrompts(t, e, "MEL-600")) != 1 {
		t.Fatalf("asking: %+v", st)
	}

	group := core.ConvKey{Interface: "fake", Chat: "g1"}
	inGroup := msg(boss, group, "in a group", first)
	inGroup.Private = false
	inChat := func(name string, in core.Inbound, want string) {
		t.Helper()
		e.put(in)
		e.replyIn(in.Conv.Chat, want)
		if st, err := rt.State("MEL-600"); err != nil || st.Phase != durable.PhaseAsking {
			t.Fatalf("%s answered the question: %+v %v", name, st, err)
		}
	}
	for _, tc := range []struct {
		name string
		in   core.Inbound
		want string
	}{
		{"no reply", msg(boss, dm, "an ordinary message", ""), "an ordinary message"},
		{"reply to another message", msg(boss, dm, "about something else", "p999"), "about something else"},
		{"a file or forward (the interface names no reply)", msg(boss, dm, "see the picture", ""), "see the picture"},
		{"command", msg(boss, dm, "!which", first), "claude"},
		{"stop word", msg(boss, dm, "stop", first), "No active run to stop."},
		{"engine override", msg(boss, dm, "!claude with an engine", first), "with an engine"},
		{"follow-up", msg(boss, dm, "!next as a follow-up", first), "as a follow-up"},
		{"employee", msg(core.Principal{Platform: "fake", ID: "employee"}, dm, "employee says red", first), "employee says red"},
		{"another owner", msg(core.SlackPrincipal("boss@example.com", "T1", "Boss"), dm, "other owner says red", first), "other owner says red"},
		{"group", inGroup, "in a group"},
		{"another chat", msg(boss, core.ConvKey{Interface: "fake", Chat: "dm-2"}, "elsewhere", first), "elsewhere"},
	} {
		inChat(tc.name, tc.in, tc.want)
	}
	if n := len(wakePrompts(t, e, "MEL-600")); n != 1 {
		t.Fatalf("wakes before the answer: %d", n)
	}

	// The owner's chat turn is running: the reply still goes to the task, at
	// once, and never steers that turn.
	e.put(msg(boss, dm, "SLEEP on this", ""))
	eventuallyTrue(t, "a running chat turn", func() bool {
		in := fakeharness.Inputs(e.state)
		return strings.Contains(in[len(in)-1].Text, "SLEEP")
	})
	turns := len(fakeharness.Inputs(e.state))
	answer := "Blue,  but *only* the lid.\n\n– no red \"ever\" 🙂"
	id := e.put(msg(boss, dm, answer, first))
	if out := e.replyIn("dm-owner", "Got it, passed to MEL-600.\n— heimdall"); out.ReplyTo != id {
		t.Fatalf("acknowledgement %+v", out)
	}
	// The next wake got it, and asked its own question.
	second := e.asked("dm-owner", "Blue or red?")
	if second == first {
		t.Fatal("second question under the first one's message")
	}
	prompts := wakePrompts(t, e, "MEL-600")
	if len(prompts) != 2 || !strings.Contains(prompts[1], answer) || !strings.Contains(prompts[1], "Blue or red?") {
		t.Fatalf("wakes %d, last:\n%s", len(prompts), prompts[len(prompts)-1])
	}
	if n := len(fakeharness.Inputs(e.state)); n != turns+1 {
		t.Fatalf("the answer reached the chat's engine: %d harness inputs, had %d", n, turns)
	}
	e.put(msg(boss, dm, "stop", ""))
	e.replyIn("dm-owner", "Stopping current run.")

	// The first question is answered: a reply to it is chat, and never
	// answers the second one.
	inChat("reply to the answered question", msg(boss, dm, "green after all", first), "green after all")

	// Closing ends the wait; a reply is then chat.
	e.put(msg(boss, dm, "!work close MEL-600 no longer needed", ""))
	phase(t, rt, "MEL-600", durable.PhaseClosed)
	e.put(msg(boss, dm, "red, sorry", second))
	e.replyIn("dm-owner", "red, sorry")
	if n := len(wakePrompts(t, e, "MEL-600")); n != 2 {
		t.Fatalf("wakes after the close: %d", n)
	}
	if strings.Contains(e.logs.String(), "Blue") || strings.Contains(e.logs.String(), "red") && strings.Contains(e.logs.String(), "sorry") {
		t.Fatalf("message text in the log:\n%s", e.logs.String())
	}
}

// A Slack watch task has no owner to ask: its ASK is a malformed answer.
func TestAskNotForSlackWatch(t *testing.T) {
	owner := core.SlackPrincipal("boss@example.com", "T1", "Boss")
	owner.SlackUserID = "U1"
	watch := core.SlackWatch{Mode: core.SlackWatchWork, Rule: "Answer questions", Revision: 1}
	route := core.ConvKey{Interface: "slack", Chat: "C1", Thread: "1.000001"}
	e, rt := workEnvWithInterface(t, func(f *fakeIface) Interface {
		return slackWatchTestIface{namedFakeIface{f, "slack"}, owner, watch, nil}
	}, false, true)
	if err := e.st.SetSlackWatch("C1", watch); err != nil {
		t.Fatal(err)
	}
	watch, err := e.st.SlackWatch("C1", "1.000001") // as stored: its revision
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Admit(durable.Commitment{
		Issue: "SLACK-WATCH-ASK", Title: "watch", Brief: say("ASK\nMay I?"),
		Owner: owner, Creator: owner.Key(), Route: route, Resource: "default",
		SlackWork: &core.SlackWork{Requester: core.SlackPrincipal("requester@example.test", "T1", "R"), Watch: watch, Rule: watch.Rule, MessageTS: route.Thread},
	}); err != nil {
		t.Fatal(err)
	}
	conv := core.ConvKey{Interface: route.Interface, Chat: core.ReviewChat("SLACK-WATCH-ASK")}
	eventuallyTrue(t, "malformed", func() bool {
		o, _, err := e.st.InboundOutcome(conv, "SLACK-WATCH-ASK/1/work/1")
		return err == nil && strings.HasPrefix(o.TurnDetail, "malformed answer")
	})
	eventuallyTrue(t, "failed wake recorded", func() bool {
		st, err := rt.State("SLACK-WATCH-ASK")
		return err == nil && st.Phase == durable.PhaseWorking && strings.Contains(st.Note, "(malformed)") && st.Question == ""
	})
	for _, out := range drain(e.f.out) {
		if strings.Contains(out.Text, "May I?") {
			t.Fatalf("asked in the thread: %+v", out)
		}
	}
}

// A question whose chat fails for good reaches the owner's other private
// chat, and the copy is that same question: the store knows it by the
// copy's own message, for the identity it was sent to only.
func TestAskFailoverCopyIsTheQuestion(t *testing.T) {
	e := newFailover(t, failing("telegram/1"))
	out := core.Outbound{Conv: core.ConvKey{Interface: "telegram", Chat: "1"}, Text: "Task has a question", PrivateTo: bossTG.Key(), Question: "MEL-1/ask/1/1"}
	out.SetFailover(bossTG)
	if rc := e.put(out); rc.State != store.OutSent {
		t.Fatalf("receipt %+v", rc)
	}
	got := drain(e.slack.out)
	if len(got) != 1 || got[0].Question != out.Question || got[0].PrivateTo != bossSlack.Key() || got[0].Conv.Thread != "" {
		t.Fatalf("copy %+v", got)
	}
	at, id := got[0].Conv, fmt.Sprint("p", got[0].ID)
	for _, tc := range []struct {
		chat    core.ConvKey
		id, who string
		want    string
	}{
		{at, id, bossSlack.Key(), out.Question},
		{core.ConvKey{Interface: at.Interface, Chat: at.Chat, Thread: id}, id, bossSlack.Key(), out.Question},
		{at, "p0", bossSlack.Key(), ""},
		{at, id, "slack:other@example.test", ""},
		{core.ConvKey{Interface: "telegram", Chat: "1"}, id, bossTG.Key(), ""},
	} {
		if q, err := e.st.QuestionAt(tc.chat, tc.id, tc.who); err != nil || q != tc.want {
			t.Errorf("%+v %s %s: %q %v", tc.chat, tc.id, tc.who, q, err)
		}
	}
}

// oneQuestion is an assistant that asks on its first wake, then reports.
type oneQuestion struct{ prompts chan string }

func (a oneQuestion) Work(_ context.Context, q durable.WorkRequest) (durable.WorkResult, error) {
	a.prompts <- q.Prompt
	if strings.HasSuffix(q.Key, "/work/1") {
		return durable.WorkResult{Turn: 1, Ask: "Blue or red?"}, nil
	}
	return durable.WorkResult{Turn: 2, Report: "done"}, nil
}

// End to end: the Telegram creator's chat is gone, the copy arrives in
// their Slack DM, and their reply in its thread answers the task; another
// person's there does not.
func TestAskFailoverCopyAnswered(t *testing.T) {
	e := newFailover(t, failing("telegram/1"))
	a := oneQuestion{make(chan string, 4)}
	rt, err := durable.Open(durable.Options{Path: filepath.Join(t.TempDir(), "durable.db"), Outbox: e.st, Assistant: a, Silence: -1, Wake: e.r.wake})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Launch(); err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.r.mu.Lock()
	e.r.ctx, e.r.opt.Work = ctx, rt
	e.r.mu.Unlock()
	rt.Command(durable.Caller{Principal: bossTG, Role: core.RoleOwner, Conv: core.ConvKey{Interface: "telegram", Chat: "1"}, MsgID: "a1", Live: true, Private: true}, "add MEL-620 Pick a color")
	<-a.prompts
	var copied core.Outbound
	select {
	case copied = <-e.slack.out:
	case <-time.After(20 * time.Second):
		t.Fatal("no copy")
	}
	want(t, copied, "Could not deliver this to telegram 1", "Blue or red?", "Just reply to this message.")
	phase(t, rt, "MEL-620", durable.PhaseAsking)
	id := fmt.Sprint("p", copied.ID)
	reply := core.Inbound{Conv: core.ConvKey{Interface: "slack", Chat: "Downer", Thread: id}, From: bossSlack, MsgID: "s1", Origin: core.OriginLive, Private: true, ReplyToBot: id, Text: "blue, please"}
	stranger := reply
	stranger.From, stranger.MsgID, stranger.Text = core.SlackPrincipal("other@example.test", "T", "Other"), "s0", "red"
	for _, in := range []core.Inbound{stranger, reply} {
		if err := e.r.accept(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case p := <-a.prompts:
		if !strings.Contains(p, "blue, please") || strings.Contains(p, "red\n") && !strings.Contains(p, "Blue or red?") {
			t.Fatalf("prompt:\n%s", p)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the reply to the copy did not answer")
	}
	select {
	case out := <-e.slack.out:
		want(t, out, "Got it, passed to MEL-620.")
	case <-time.After(20 * time.Second):
		t.Fatal("no acknowledgement")
	}
}

// warmSayAccounts are warmAccounts whose fake also takes SAY= and CONTROL=.
type warmSayAccounts struct{ Accounts }

func (a warmSayAccounts) Prepare(role core.Role, memory bool, bin string) (harness.Launch, error) {
	l, err := a.Accounts.Prepare(role, memory, bin)
	l.Env = append(l.Env, "FAKE_WARM_SAY=1")
	return l, err
}

// task_answer through the real control and a warm assistant process: the
// task gets the owner's own message of the turn that called it, never an
// earlier turn's and never text from the model, and nothing when the owner
// wrote before the question was asked.
func TestAskAnsweredInChat(t *testing.T) {
	ctlDir := filepath.Join(t.TempDir(), "ctl")
	t.Setenv("FAKE_CONTROL_SOCKET", filepath.Join(ctlDir, "control.sock"))
	e := setup(t, core.ModeCorporate, []string{"claude"}, "claude")
	e.stop()
	stopOnce.Delete(e.st)
	e.opt.Accounts = warmSayAccounts{warmAccounts{e.opt.Accounts}}
	e.opt.Access.Owners = map[string]bool{tgBoss.Key(): true}
	e.sched = &scheduler.Config{DefaultTZ: "Europe/Kyiv", MaxConcurrent: 2, PerCreator: 1, GraceRecurring: 2 * time.Hour, GraceOneOff: 24 * time.Hour, PauseAfter: 3, Interfaces: []string{"telegram"}}
	rt, _ := intakeStart(t, e, filepath.Join(t.TempDir(), "durable.db"), ctlDir)
	call := func(action, req string) string {
		args, _ := json.Marshal(map[string]string{"action": action, "id": "MEL-610", "request_id": req})
		return control(string(args))
	}
	e.askBoss("hello, a first turn of this session")
	e.askBoss("!work add MEL-610 Pick a color " + say("ASK\nBlue or red?"))
	want(t, e.reply(), "Blue or red?")
	phase(t, rt, "MEL-610", durable.PhaseAsking)
	time.Sleep(1100 * time.Millisecond) // messages are compared in whole seconds

	text := "for that color:  red, matte " + call("task_answer", "a1")
	e.put(core.Inbound{Conv: ownerDM, From: tgBoss, Text: text, Private: true})
	for saw := 0; saw != 3; { // the turn's reply and the next question, either first
		out := e.reply()
		if strings.Contains(out.Text, "has a question") {
			saw |= 1
		} else {
			saw |= 2
		}
	}
	// The wake got the message as written, tool call included; from a wake
	// the call is refused.
	recs := controlRecords(t, e.state)
	if len(recs) != 2 || recs[0].IsError || !strings.Contains(recs[0].Text, "Got it, passed to MEL-610.") || !recs[1].IsError {
		t.Fatalf("task_answer %+v", recs)
	}
	prompts := wakePrompts(t, e, "MEL-610")
	if len(prompts) != 2 || !strings.Contains(prompts[1], text) || strings.Contains(prompts[1], "hello, a first turn") {
		t.Fatalf("wakes %d, last:\n%s", len(prompts), prompts[len(prompts)-1])
	}

	// Asked again, and shown to its owner.
	phase(t, rt, "MEL-610", durable.PhaseAsking)
	if list, _ := rt.Task(durable.Caller{Principal: tgBoss, Role: core.RoleOwner, Conv: ownerDM, Live: true, Private: true}, "show", "MEL-610", "", ""); !strings.Contains(list, "Blue or red?") {
		t.Fatalf("task_show %q", list)
	}
}

// ownWords reads only the turn's own live messages, as stored: a !command
// word aside, accepted steers included, and nothing older than the
// question.
func TestOwnWords(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r := &Router{store: st}
	var ids []int64
	for i, text := range []string{"!claude red", "and matte", "another turn"} {
		in := core.Inbound{Conv: ownerDM, From: tgBoss, Origin: core.OriginLive, Text: text, MsgID: fmt.Sprint("m", i), Private: true}
		id, _, err := st.AddInbound(in)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id.ID)
	}
	turn, err := st.StartTurn(ownerDM, core.RoleOwner, tgBoss.Key(), "m0", ids[:1], "")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(st.Steering(turn, ids[1]), st.Steered(turn, ids[1])); err != nil {
		t.Fatal(err)
	}
	from, text, err := r.ownWords(turn, time.Now().Add(-time.Minute))
	if err != nil || from != "telegram:"+ownerDM.Chat+":m0" || text != "red\n\nand matte" {
		t.Fatalf("%q %q %v", from, text, err)
	}
	if _, _, err := r.ownWords(turn, time.Now().Add(time.Minute)); err == nil {
		t.Fatal("a message older than the question answered it")
	}
}
