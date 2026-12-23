package durable

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

// asker is the owner in their private chat, where questions are answered.
func asker() Caller {
	c := owner
	c.Private = true
	return c
}

// asking waits until issue's question is open and was sent, and returns it.
func (e *env) asking(issue string) State {
	e.t.Helper()
	var st State
	waitFor(e.t, 20*time.Second, issue+" asking", func() bool {
		st, _ = e.rt.State(issue)
		return st.Phase == PhaseAsking && len(outbound(e.t, e.dir, st.Question+"\n\nJust reply")) > 0
	})
	return st
}

func (e *env) answer(c Caller, question, from, text string) bool {
	e.t.Helper()
	_, taken, err := e.rt.Answer(c, question, from, text)
	if err != nil {
		e.t.Fatal(err)
	}
	return taken
}

func wakeKeys(issue string, attempt, n int) (keys []string) {
	for i := range n {
		keys = append(keys, fmt.Sprintf("%s/%d/work/%d", issue, attempt, i+1))
	}
	return keys
}

// The text after !work retry ISSUE reaches the next wake word for word,
// line breaks and spacing included.
func TestRetryTextReachesNextWake(t *testing.T) {
	fastWakes(t)
	a := &planAssistant{plan: map[string]WorkResult{
		"MEL-500/1/work/1": {Turn: 1, Held: "the harness asked for a native approval", Class: WakeApproval},
		"MEL-500/1/work/2": {Turn: 2, Wait: time.Millisecond, Next: "check the order"},
		"MEL-500/1/work/3": {Turn: 3, Report: "done"},
	}}
	e := open(t, t.TempDir(), Options{Assistant: a, Silence: -1})
	defer e.close()
	e.cmd("add MEL-500 Order the labels")
	e.held("MEL-500", "approval")
	if got := e.cmdAs("r1", "work retry  mel-500  Use the  blue ones,\nnot retry MEL-500 red."); got != "Sent retry to MEL-500." {
		t.Fatal(got)
	}
	e.phase("MEL-500", PhaseReported, 1)
	if p := a.prompt("MEL-500/1/work/2"); !strings.Contains(p, "Use the  blue ones,\nnot retry MEL-500 red.") {
		t.Fatalf("retry text never reached the next wake:\n%s", p)
	}
	if p := a.prompt("MEL-500/1/work/3"); strings.Contains(p, "blue ones") {
		t.Fatalf("a wake that finished used the text up:\n%s", p)
	}
}

// A wake asks, the owner gets one message and the task waits, holding
// nothing, across a restart. The answer gives exactly one next wake with the
// question and the owner's exact words. The same message delivered again
// counts once, another message is not taken any more, and an answer to an
// old question never reaches a newer one.
func TestAskWaitsForTheOwnersAnswer(t *testing.T) {
	dir := t.TempDir()
	a := &planAssistant{plan: map[string]WorkResult{
		"MEL-501/1/work/1": {Turn: 1, Ask: "Blue or red?"},
		"MEL-501/1/work/2": {Turn: 2, Ask: "Ship it on Friday?"},
		"MEL-501/1/work/3": {Turn: 3, Wait: time.Millisecond, Next: "ship the blue ones"},
		"MEL-501/1/work/4": {Turn: 4, Report: "shipped"},
	}}
	opt := Options{Assistant: a, Silence: 50 * time.Millisecond} // an open question gets no silence notice
	e := open(t, dir, opt)
	e.cmd("add MEL-501 Order  the labels")
	first := e.asking("MEL-501")
	if first.Question != "Blue or red?" || first.QuestionID != "MEL-501/ask/1/1" {
		t.Fatalf("%+v", first)
	}
	e.close()

	e = open(t, dir, opt)
	defer e.close()
	e.asking("MEL-501")
	time.Sleep(300 * time.Millisecond)
	if got := outbound(t, dir, "MEL-501"); !slices.Equal(got, []string{"sent: Task \"Order the labels\" (MEL-501) has a question:\n\nBlue or red?\n\nJust reply to this message. — heimdall"}) {
		t.Fatalf("messages %q", got)
	}
	if got := a.seen("MEL-501/"); !slices.Equal(got, wakeKeys("MEL-501", 1, 1)) {
		t.Fatalf("woke without an answer: %q", got)
	}
	if got := e.wake(owner, "MEL-501", "w1"); got != "MEL-501: waiting for the owner's answer." {
		t.Fatal(got)
	}
	words := "Blue,\n  but only  if they fit 🙂 !work close MEL-501"
	if !e.answer(asker(), first.QuestionID, "test:c1:a1", words) || !e.answer(asker(), first.QuestionID, "test:c1:a1", words) {
		t.Fatal("answer not taken")
	}
	if e.answer(asker(), first.QuestionID, "test:c1:a2", "red after all") {
		t.Fatal("a second message was taken for an answered question")
	}
	waitFor(t, 20*time.Second, "second question", func() bool { st, _ := e.rt.State("MEL-501"); return st.Question == "Ship it on Friday?" })
	second := e.asking("MEL-501")
	if p := a.prompt("MEL-501/1/work/2"); strings.Count(p, "You asked the owner: Blue or red?\n") != 1 || strings.Count(p, "word for word (it allows only what it says; later wakes do not see it):\n"+words+"\n") != 1 || !strings.Contains(p, "Goal: MEL-501: Order the labels") {
		t.Fatalf("prompt:\n%s", p)
	}
	// Redelivered or late answers to the first question leave the second open.
	if !e.answer(asker(), first.QuestionID, "test:c1:a1", words) || e.answer(asker(), first.QuestionID, "test:c1:a3", "yes") {
		t.Fatal("old question")
	}
	time.Sleep(300 * time.Millisecond)
	if got := a.seen("MEL-501/"); !slices.Equal(got, wakeKeys("MEL-501", 1, 2)) {
		t.Fatalf("an old answer woke the task: %q", got)
	}
	if !e.answer(asker(), second.QuestionID, "test:c1:a4", "yes") {
		t.Fatal("second answer not taken")
	}
	e.phase("MEL-501", PhaseReported, 1)
	if got := a.seen("MEL-501/"); !slices.Equal(got, wakeKeys("MEL-501", 1, 4)) {
		t.Fatalf("wakes %q", got)
	}
	// Both answers until a wake finishes; then they are used up.
	if p := a.prompt("MEL-501/1/work/3"); !strings.Contains(p, words) || !strings.Contains(p, "Ship it on Friday?") || !strings.HasSuffix(p[:strings.Index(p, "\nDo the next step")], ":\nyes") {
		t.Fatalf("prompt:\n%s", p)
	}
	if p := a.prompt("MEL-501/1/work/4"); strings.Contains(p, "You asked the owner") || !strings.Contains(p, "next action: ship the blue ones") {
		t.Fatalf("prompt:\n%s", p)
	}
	if n := len(outbound(t, dir, "has a question")); n != 2 {
		t.Fatalf("%d question messages", n)
	}
	if st, _ := e.rt.State("MEL-501"); st.Question != "" || st.QuestionID != "" {
		t.Fatalf("%+v", st)
	}
}

// Two messages at once: one is the answer, and exactly one wake follows.
func TestAskAnswerRace(t *testing.T) {
	a := &planAssistant{plan: map[string]WorkResult{
		"MEL-502/1/work/1": {Turn: 1, Ask: "Go?"},
		"MEL-502/1/work/2": {Turn: 2, Report: "gone"},
	}}
	e := open(t, t.TempDir(), Options{Assistant: a, Silence: -1})
	defer e.close()
	e.cmd("add MEL-502 Race")
	q := e.asking("MEL-502").QuestionID
	var wg sync.WaitGroup
	var mu sync.Mutex
	var won []string
	for i := range 8 {
		wg.Go(func() {
			text := fmt.Sprintf("answer %d", i)
			_, taken, err := e.rt.Answer(asker(), q, "test:c1:"+text, text)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			}
			if taken {
				won = append(won, text)
			}
		})
	}
	wg.Wait()
	if len(won) != 1 {
		t.Fatalf("answers taken: %q", won)
	}
	e.phase("MEL-502", PhaseReported, 1)
	if p := a.prompt("MEL-502/1/work/2"); !strings.Contains(p, "\n"+won[0]+"\n") {
		t.Fatalf("%q won, prompt:\n%s", won[0], p)
	}
}

// Only the creator (or the same person's other account), as an owner, live,
// in a private chat, answers.
func TestAskOnlyTheCreatorAnswers(t *testing.T) {
	a := &planAssistant{plan: map[string]WorkResult{"MEL-503/1/work/1": {Turn: 1, Ask: "Go?"}}, def: func(string) WorkResult { return WorkResult{Turn: 2, Report: "ok"} }}
	e := open(t, t.TempDir(), Options{Assistant: a, Silence: -1})
	defer e.close()
	e.cmd("add MEL-503 Private")
	q := e.asking("MEL-503").QuestionID
	other := func(edit func(*Caller)) Caller { c := asker(); edit(&c); return c }
	stranger := core.Principal{Platform: "test", ID: "someone"}
	for name, c := range map[string]Caller{
		"group":        other(func(c *Caller) { c.Private = false }),
		"employee":     other(func(c *Caller) { c.Role = core.RoleEmployee }),
		"not live":     other(func(c *Caller) { c.Live = false }),
		"other owner":  other(func(c *Caller) { c.Principal = stranger }),
		"no such link": other(func(c *Caller) { c.Principal = stranger; c.Same = func(core.Principal) bool { return false } }),
	} {
		if e.answer(c, q, "test:c1:x", "yes") {
			t.Fatalf("%s answered", name)
		}
	}
	if e.answer(asker(), "MEL-503/ask/1/9", "test:c1:x", "yes") || e.answer(asker(), q, "test:c1:x", " \n") {
		t.Fatal("answered another question, or with nothing")
	}
	alias := other(func(c *Caller) {
		c.Principal = stranger
		c.Same = func(p core.Principal) bool { return p.Key() == owner.Principal.Key() }
	})
	if !e.answer(alias, q, "test:c1:y", "yes") {
		t.Fatal("the same person's other account was refused")
	}
	e.phase("MEL-503", PhaseReported, 1)
}

// !work close, pause, resume and retry work while a question is open.
func TestAskCommandsWhileOpen(t *testing.T) {
	a := &planAssistant{def: func(key string) WorkResult {
		if strings.HasSuffix(key, "/work/1") {
			return WorkResult{Turn: 1, Ask: "Go with " + key[:7] + "?"}
		}
		return WorkResult{Turn: 2, Report: "ok"}
	}}
	e := open(t, t.TempDir(), Options{Assistant: a, Silence: -1})
	defer e.close()
	for _, i := range []string{"MEL-504", "MEL-505", "MEL-506"} {
		e.cmd("add " + i + " Question")
	}
	// close
	q := e.asking("MEL-504").QuestionID
	e.cmdAs("c1", "close MEL-504 not needed")
	e.phase("MEL-504", PhaseClosed, 1)
	if e.answer(asker(), q, "test:c1:late", "yes") {
		t.Fatal("answered a closed task")
	}
	if n := len(a.seen("MEL-504/")); n != 1 {
		t.Fatalf("closed task woke: %d", n)
	}
	// pause, answer, resume
	q = e.asking("MEL-505").QuestionID
	e.cmd("pause MEL-505")
	if got := e.rt.Command(asker(), "list"); !strings.Contains(got, "MEL-505 Question — paused by owner test:owner (never expires; !work resume); waiting for your answer since ") {
		t.Fatal(got)
	}
	reply, taken, err := e.rt.Answer(asker(), q, "test:c1:p", "yes, paused")
	if err != nil || !taken || !strings.Contains(reply, "!work resume MEL-505") {
		t.Fatal(reply, taken, err)
	}
	time.Sleep(300 * time.Millisecond)
	if n := len(a.seen("MEL-505/")); n != 1 {
		t.Fatalf("paused task woke: %d", n)
	}
	e.cmd("resume MEL-505")
	e.phase("MEL-505", PhaseReported, 1)
	if p := a.prompt("MEL-505/1/work/2"); !strings.Contains(p, "\nyes, paused\n") {
		t.Fatal(p)
	}
	// retry: on without an answer, with its text
	q = e.asking("MEL-506").QuestionID
	e.cmdAs("r1", "retry MEL-506 decide yourself")
	e.phase("MEL-506", PhaseReported, 1)
	if p := a.prompt("MEL-506/1/work/2"); !strings.Contains(p, "did not answer it") || !strings.Contains(p, "\ndecide yourself\n") {
		t.Fatal(p)
	}
	if e.answer(asker(), q, "test:c1:late", "yes") {
		t.Fatal("answered a question the owner skipped")
	}
}

// The list and the task show the open question; a shared chat learns only
// that there is one.
func TestAskShown(t *testing.T) {
	a := &planAssistant{plan: map[string]WorkResult{
		"MEL-507/1/work/1": {Turn: 1, Ask: "Pay\nthe 40k?"},
		"MEL-507/1/work/2": {Turn: 2, Report: "ok"},
	}}
	e := open(t, t.TempDir(), Options{Assistant: a, Silence: -1})
	defer e.close()
	e.cmd("add MEL-507 Pay")
	e.asking("MEL-507")
	for _, cmd := range []string{"list", "show MEL-507"} {
		if got := e.rt.Command(asker(), cmd); !strings.Contains(got, "waiting for your answer since ") || !strings.Contains(got, ": Pay the 40k? (reply to its message)") {
			t.Fatalf("%s: %s", cmd, got)
		}
		if got := e.cmd(cmd); !strings.Contains(got, "waiting for your answer since ") || strings.Contains(got, "40k") {
			t.Fatalf("shared %s: %s", cmd, got)
		}
	}
	// The admin export carries the open question for the owner's page, and
	// drops it once it is answered.
	out, err := e.rt.Export(time.Now())
	if err != nil || !strings.Contains(string(out), `"phase":"waiting_for_owner"`) || !strings.Contains(string(out), `"needs_owner":true`) || !strings.Contains(string(out), `"question":"Pay\nthe 40k?","question_id":"MEL-507/ask/1/1"`) {
		t.Fatalf("%s %v", out, err)
	}
	if !e.answer(asker(), "MEL-507/ask/1/1", "test:c1:1", "yes") {
		t.Fatal("not taken")
	}
	e.phase("MEL-507", PhaseReported, 1)
	if out, err = e.rt.Export(time.Now()); err != nil || strings.Contains(string(out), "40k") || strings.Contains(string(out), "question") {
		t.Fatalf("answered: %s %v", out, err)
	}
}

// At most maxQuestions questions an attempt; the next one stops the task as
// the other caps do, and is not sent.
func TestAskIsCapped(t *testing.T) {
	if maxQuestions != 10 {
		t.Fatalf("production cap %d, want 10", maxQuestions)
	}
	maxQuestions = 2
	t.Cleanup(func() { maxQuestions = 10 })
	a := &planAssistant{def: func(key string) WorkResult {
		if strings.HasSuffix(key, "/4") {
			return WorkResult{Turn: 4, Report: "ok"}
		}
		return WorkResult{Turn: 1, Ask: "Question of " + key + "?"}
	}}
	e := open(t, t.TempDir(), Options{Assistant: a, Silence: -1})
	defer e.close()
	e.cmd("add MEL-508 Curious")
	for i := 1; i <= 2; i++ {
		waitFor(t, 20*time.Second, "question", func() bool {
			st, _ := e.rt.State("MEL-508")
			return st.QuestionID == fmt.Sprintf("MEL-508/ask/1/%d", i)
		})
		if !e.answer(asker(), fmt.Sprintf("MEL-508/ask/1/%d", i), fmt.Sprintf("test:c1:%d", i), "yes") {
			t.Fatal("not taken")
		}
	}
	e.held("MEL-508", "asked 2 questions")
	waitFor(t, 10*time.Second, "line", func() bool {
		return len(outbound(t, e.dir, "(MEL-508) needs you: it asked 2 questions without finishing.")) == 1
	})
	if n := len(outbound(t, e.dir, "has a question")); n != 2 {
		t.Fatalf("%d questions sent", n)
	}
	e.cmdAs("r1", "retry MEL-508")
	e.phase("MEL-508", PhaseReported, 1)
	if p := a.prompt("MEL-508/1/work/4"); !strings.Contains(p, "never reached the owner: Question of MEL-508/1/work/3?") {
		t.Fatal(p)
	}
}

// A question that cannot be delivered holds the task; !work retry sends it
// again, and it can then be answered.
func TestAskUndelivered(t *testing.T) {
	chatMode.Store("askfail", "fail")
	defer chatMode.Delete("askfail")
	a := &planAssistant{plan: map[string]WorkResult{
		"MEL-509/1/work/1": {Turn: 1, Ask: "Go?"},
		"MEL-509/1/work/2": {Turn: 2, Report: "ok"},
	}}
	e := open(t, t.TempDir(), Options{Assistant: a, Silence: -1})
	defer e.close()
	c := asker()
	c.Conv.Chat = "askfail"
	e.rt.Command(c, "add MEL-509 Broken chat")
	e.held("MEL-509", "(MEL-509/ask/1/1) failed: chat not found")
	chatMode.Store("askfail", "ok")
	c.MsgID = "r1"
	e.rt.Command(c, "retry MEL-509")
	waitFor(t, 20*time.Second, "sent again", func() bool {
		st, _ := e.rt.State("MEL-509")
		return st.Phase == PhaseAsking && slices.ContainsFunc(outbound(t, e.dir, "has a question"), func(s string) bool { return strings.HasPrefix(s, "sent:") })
	})
	if !e.answer(c, "MEL-509/ask/1/1", "test:askfail:1", "yes") {
		t.Fatal("not taken")
	}
	e.phase("MEL-509", PhaseReported, 1)
}

// A question goes to the owner's private chat only: the top level of a
// Slack chat, and never the group an old task was added in.
func TestAskAddress(t *testing.T) {
	r := &Runtime{opt: Options{Outbox: testOutbox{}}}
	slackDM := core.ConvKey{Interface: "slack", Chat: "D1", Thread: "1.2"}
	for name, tc := range map[string]struct {
		c    Commitment
		want core.Outbound
	}{
		"slack private": {Commitment{Creator: "slack:o", Route: slackDM, Private: true, ReplyTo: "1.2"}, core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: "D1"}, PrivateTo: "slack:o"}},
		"telegram":      {Commitment{Creator: "telegram:1", Route: core.ConvKey{Interface: "telegram", Chat: "1"}, Private: true, ReplyTo: "9"}, core.Outbound{Conv: core.ConvKey{Interface: "telegram", Chat: "1"}, ReplyTo: "9", PrivateTo: "telegram:1"}},
		"old group":     {Commitment{Creator: "test:owner", Route: core.ConvKey{Interface: "slack", Chat: "C1", Thread: "3.4"}, ReplyTo: "3.4", SlackOwnerTag: true}, core.Outbound{Conv: ownerDM, PrivateTo: "test:owner"}},
	} {
		out := core.Outbound{Conv: tc.c.notices(), ReplyTo: tc.c.ReplyTo, SlackOwnerTag: tc.c.SlackOwnerTag}
		if tc.c.Private {
			out.PrivateTo = tc.c.Creator
		}
		if err := r.address(tc.c, &out); err != nil || out.Conv != tc.want.Conv || out.ReplyTo != tc.want.ReplyTo || out.PrivateTo != tc.want.PrivateTo || out.SlackOwnerTag {
			t.Fatalf("%s: %+v %v", name, out, err)
		}
	}
}

// task_answer takes the owner's own message of the turn, written since the
// question, never the request's; exactly the creator, in private.
func TestTaskAnswer(t *testing.T) {
	a := &planAssistant{plan: map[string]WorkResult{
		"MEL-510/1/work/1": {Turn: 1, Ask: "Go?"},
		"MEL-510/1/work/2": {Turn: 2, Report: "ok"},
	}}
	e := open(t, t.TempDir(), Options{Assistant: a, Silence: -1})
	defer e.close()
	e.cmd("add MEL-510 Answer in chat")
	asked := e.asking("MEL-510").Since
	c := asker()
	do := func(c Caller, issue string) (string, bool) { return e.rt.Task(c, "answer", issue, "model text", "r1") }
	if got, ok := do(c, "MEL-510"); ok || got != "Unsupported task action." {
		t.Fatal(got)
	}
	c.Answer = func(since time.Time) (string, string, error) {
		if !since.Equal(asked) { // not even earlier in the same second
			t.Errorf("since %s, asked %s", since, asked)
		}
		return "", "", errors.New("nothing written")
	}
	if got, ok := do(c, "MEL-510"); ok || got != "MEL-510: nothing written" {
		t.Fatal(got)
	}
	c.Answer = func(time.Time) (string, string, error) { return "test:c1:own", "yes, go", nil }
	for name, bad := range map[string]func(*Caller){
		"alias":  func(c *Caller) { c.Principal.ID = "other"; c.Same = func(core.Principal) bool { return true } },
		"group":  func(c *Caller) { c.Private = false },
		"origin": func(c *Caller) { c.Origin = OriginTrustedT3 },
	} {
		b := c
		bad(&b)
		if got, ok := do(b, "MEL-510"); ok {
			t.Fatalf("%s: %s", name, got)
		}
	}
	if got, ok := do(c, "mel-510"); !ok || got != "Got it, passed to MEL-510." {
		t.Fatal(got)
	}
	e.phase("MEL-510", PhaseReported, 1)
	if p := a.prompt("MEL-510/1/work/2"); !strings.Contains(p, "\nyes, go\n") || strings.Contains(p, "model text") {
		t.Fatal(p)
	}
	if got, ok := do(c, "MEL-510"); ok || got != "MEL-510: no open question." {
		t.Fatal(got)
	}
}

// The wake is told about ASK; a Slack watch task is not.
func TestAskPrompt(t *testing.T) {
	w := &run{c: Commitment{Issue: "MEL-1", Brief: "b"}, st: State{Attempt: 1}}
	if p := workPrompt(w, "", ""); !strings.Contains(p, "one of three forms only") || !strings.Contains(p, "\nASK on the first line") {
		t.Fatal(p)
	}
	w.c.SlackWork = &core.SlackWork{}
	if p := workPrompt(w, "", ""); strings.Contains(p, "ASK") {
		t.Fatal(p)
	}
}
