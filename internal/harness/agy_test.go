package harness_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/fakeharness"
	"github.com/misunders2d/heimdall/internal/harness"
)

// AGY over ACP (`agy acp`, AgentNet 28fe4fc8 agyacp.go): steer handover,
// answered-first steers, cancel, resume/load, images, rules, permissions,
// sign-in, progress and warm reuse, against the ACP fake.

func agySpec(t *testing.T) (harness.Spec, string) {
	bin, state := fakeharness.Install(t, "agy")
	return harness.Spec{Harness: "agy", Prompt: "hello", Launch: launch(t, bin, "agy", true), Caller: protocolCaller}, state
}

func agyStart(t *testing.T, s harness.Spec) *harness.Run {
	t.Helper()
	r, err := harness.Start(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Stop("test end"); <-r.Exited() })
	return r
}

func waitReady(t *testing.T, r *harness.Run) {
	t.Helper()
	select {
	case <-r.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("agy never ready")
	}
}

func agyResult(t *testing.T, r *harness.Run) harness.Result {
	t.Helper()
	select {
	case <-r.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("agy turn timeout")
	}
	return r.Result()
}

// The handover (agy 1.5.27): the earlier prompt ends with a bare end_turn
// and the turn ends with the steered prompt's reply, one answer.
func TestAgySteerHandover(t *testing.T) {
	s, state := agySpec(t)
	s.Prompt = "start WAIT_STEER"
	r := agyStart(t, s)
	waitReady(t, r)
	if got := r.Steer(context.Background(), "s1", "and more FINISH", nil); got != harness.SteerAccepted {
		t.Fatalf("steer: %s", got)
	}
	if got := r.Steer(context.Background(), "s1", "and more FINISH", nil); got != harness.SteerAccepted && got != harness.SteerQueued {
		t.Fatalf("repeated steer: %s", got)
	}
	res := agyResult(t, r)
	if res.Failure != "" || res.Unclean || len(res.Answers) != 1 || !strings.Contains(res.Answer, "steers=1") {
		t.Fatalf("result %+v", res)
	}
	var steers int
	for _, in := range fakeharness.Inputs(state) {
		if in.Kind == "steer" {
			steers++
		}
	}
	if steers != 1 {
		t.Fatalf("%d steers reached agy", steers)
	}
}

// agy answered the prompt (with usage) before it read the steer: the answer
// stands, the steer is unknown (never replayed), agy is told to cancel it
// and the session is not resumed.
func TestAgySteerAnsweredFirst(t *testing.T) {
	s, state := agySpec(t)
	s.Prompt = "start WAIT_STEER FINALFIRST"
	r := agyStart(t, s)
	waitReady(t, r)
	if got := r.Steer(context.Background(), "s1", "late input", nil); got != harness.SteerUnknown {
		t.Fatalf("steer: %s", got)
	}
	res := agyResult(t, r)
	if !strings.HasPrefix(res.Answer, "early answer:") || !res.Unclean || !strings.Contains(res.Warning, "not confirmed") {
		t.Fatalf("result %+v", res)
	}
	eventually(t, "session/cancel sent", func() bool { _, err := os.Stat(filepath.Join(state, "agy-cancel")); return err == nil })
}

// A stop on a warm agy sends session/cancel (the native interrupt), then
// discards the process.
func TestAgyCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, state := agySpec(t)
	s.Prompt = "start WAIT_STEER"
	r, err := harness.NewPool(harness.WarmConfig{}).Start(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	waitReady(t, r)
	r.Cancel()
	if res := agyResult(t, r); !res.Cancelled {
		t.Fatalf("result %+v", res)
	}
	<-r.Exited()
	if _, err := os.Stat(filepath.Join(state, "agy-cancel")); err != nil {
		t.Fatal("no session/cancel")
	}
}

// Rules go in systemPrompt.append at every cold start; the owner's policy
// never (agy loads it itself). A cold resume sends the current rules,
// which replace the conversation's (a session begun without rules, or
// under older ones, gets them); session/load's replay is never the answer.
func TestAgyRulesAndResume(t *testing.T) {
	for _, load := range []bool{false, true} {
		t.Run(map[bool]string{false: "resume", true: "load"}[load], func(t *testing.T) {
			s, state := agySpec(t)
			if load {
				s.Launch.Env = append(s.Launch.Env, "FAKE_AGY_LOAD=1")
			}
			s.Instructions = "RULES-X"
			s.Policy = harness.PolicySnapshot{Text: "POLICY-Y", Hash: "h"}
			first := agyResult(t, agyStart(t, s))
			if first.Failure != "" || first.SessionID == "" {
				t.Fatalf("first %+v", first)
			}
			s.Session = harness.Session{ID: first.SessionID, Resume: true}
			s.Prompt = "again"
			s.Instructions = "RULES-Z"
			second := agyResult(t, agyStart(t, s))
			if second.Failure != "" || second.SessionID != first.SessionID || !strings.HasPrefix(second.Answer, "agy#2 resumed=true") || strings.Contains(second.Answer, "REPLAYED") {
				t.Fatalf("second %+v", second)
			}
			ins := fakeharness.Inputs(state)
			if len(ins) != 2 || ins[0].Instructions != "RULES-X" || ins[1].Instructions != "RULES-Z" {
				t.Fatalf("inputs %+v", ins)
			}
		})
	}
}

func TestAgyResumeUnknownConversationFails(t *testing.T) {
	s, _ := agySpec(t)
	s.Session = harness.Session{ID: "0a0b0c0d-0000-4000-8000-000000000000", Resume: true}
	res := agyResult(t, agyStart(t, s))
	if res.Failure == "" || res.Ready || res.Answer != "" {
		t.Fatalf("result %+v", res)
	}
}

func TestAgyImagesNative(t *testing.T) {
	s, state := agySpec(t)
	s.Images = []harness.Image{{MIME: "image/png", Data: []byte("\x89PNG fake")}}
	if res := agyResult(t, agyStart(t, s)); res.Failure != "" {
		t.Fatalf("result %+v", res)
	}
	if ins := fakeharness.Inputs(state); len(ins) != 1 || ins[0].Images != 1 {
		t.Fatalf("inputs %+v", ins)
	}
}

// A permission is rejected once (never allowed) and the turn needs a human;
// any other client request is refused the same way.
func TestAgyPermissionRejectedOnce(t *testing.T) {
	for _, word := range []string{"ASK_HUMAN", "ASK_INPUT"} {
		t.Run(word, func(t *testing.T) {
			s, state := agySpec(t)
			s.Prompt = "x " + word
			res := agyResult(t, agyStart(t, s))
			if res.NeedsHuman == "" || res.Answer != "" || res.Failure != "" {
				t.Fatalf("result %+v", res)
			}
			var reply struct {
				Result *struct {
					Outcome struct{ Outcome, OptionID string } `json:"outcome"`
				} `json:"result"`
				Error *struct{ Code int } `json:"error"`
			}
			raw, _ := os.ReadFile(filepath.Join(state, "agy-permission"))
			if json.Unmarshal(raw, &reply) != nil {
				t.Fatalf("no reply: %s", raw)
			}
			if word == "ASK_HUMAN" && (reply.Result == nil || reply.Result.Outcome.Outcome != "selected" || reply.Result.Outcome.OptionID != "deny") {
				t.Fatalf("permission reply %s", raw)
			}
			if word == "ASK_INPUT" && (reply.Error == nil || reply.Error.Code != -32601) {
				t.Fatalf("request reply %s", raw)
			}
		})
	}
}

func TestAgySignInIsAFailureBeforeReady(t *testing.T) {
	s, _ := agySpec(t)
	s.Launch.Env = append(s.Launch.Env, "FAKE_AGY_AUTH=1")
	res := agyResult(t, agyStart(t, s))
	if res.Ready || !strings.Contains(res.Failure, "sign-in") {
		t.Fatalf("result %+v", res)
	}
}

// Tool starts are reported (the router's "no tool started" evidence) by
// name, never by title; text before a tool is commentary, not the answer.
func TestAgyToolProgress(t *testing.T) {
	s, _ := agySpec(t)
	s.Prompt = "x TOOL"
	var mu sync.Mutex
	var seen []harness.Progress
	s.Progress = func(p harness.Progress) { mu.Lock(); seen = append(seen, p); mu.Unlock() }
	res := agyResult(t, agyStart(t, s))
	if res.Failure != "" || strings.Contains(res.Answer, "Let me check") {
		t.Fatalf("result %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	var started, done bool
	for _, p := range seen {
		if strings.Contains(p.Tool+p.Text, "private-args") {
			t.Fatalf("progress leaked a title: %+v", p)
		}
		if p.Tool == "run_command" {
			started = started || !p.Completed
			done = done || p.Completed && !p.Error
		}
	}
	if !started || !done {
		t.Fatalf("progress %+v", seen)
	}
}

// Owners run trusted (agy acp ignores --mode); the bypass is the owner's.
func TestAgyOwnerLaunchSkipsPermissions(t *testing.T) {
	s, _ := agySpec(t)
	capture := filepath.Join(t.TempDir(), "launch.json")
	s.Launch.Env = append(s.Launch.Env, "FAKE_CAPTURE_LAUNCH="+capture)
	if res := agyResult(t, agyStart(t, s)); res.Failure != "" {
		t.Fatalf("result %+v", res)
	}
	var got struct{ Args []string }
	raw, _ := os.ReadFile(capture)
	if json.Unmarshal(raw, &got) != nil || len(got.Args) != 2 || got.Args[0] != "acp" || got.Args[1] != "--dangerously-skip-permissions" {
		t.Fatalf("owner args %s", raw)
	}
	s.Caller.Role = core.RoleEmployee
	if _, err := harness.Start(context.Background(), s); err == nil {
		t.Fatal("employee agy launched")
	}
}

// A warm agy process takes the next turn of its conversation with only
// session/prompt; per-harness caps evict the oldest idle one.
func TestWarmAgyReusesProcess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, state := agySpec(t)
	s.Instructions = "RULES-X"
	p := harness.NewPool(harness.WarmConfig{})
	first := pooledTurn(t, p, ctx, s)
	if !first.Warm() {
		t.Fatal("agy not retained")
	}
	s.Session = harness.Session{ID: first.Result().SessionID, Resume: true}
	s.Prompt = "start WAIT_STEER"
	second, err := p.Start(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if second.Process() != first.Process() {
		t.Fatal("agy did not reuse its process")
	}
	waitReady(t, second)
	if got := second.Steer(ctx, "s1", "warm FINISH", nil); got != harness.SteerAccepted {
		t.Fatalf("warm steer: %s", got)
	}
	if res := agyResult(t, second); res.Failure != "" || !strings.HasPrefix(res.Answer, "agy#2") || !strings.Contains(res.Answer, "steers=1") || res.SessionID != first.Result().SessionID {
		t.Fatalf("second %+v", res)
	}
	if !second.Warm() {
		t.Fatal("second turn not retained")
	}
	data, _ := os.ReadFile(filepath.Join(state, "pids"))
	if n := len(strings.Fields(string(data))); n != 1 {
		t.Fatalf("%d agy processes", n)
	}
	p.Invalidate(s.Caller.Conv, "")
	<-first.Exited()
}

func TestWarmAgyPerHarnessCap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, _ := agySpec(t)
	p := harness.NewPool(harness.WarmConfig{MaxWarmPerHarness: map[string]int{"agy": 1}})
	a := pooledTurn(t, p, ctx, s)
	other := s
	other.Caller.Conv = core.ConvKey{Interface: "telegram", Chat: "-200"}
	b := pooledTurn(t, p, ctx, other)
	if !b.Warm() {
		t.Fatal("newest agy not retained")
	}
	select {
	case <-a.Exited():
	case <-time.After(5 * time.Second):
		t.Fatal("oldest agy kept over its cap")
	}
	p.Invalidate(other.Caller.Conv, "")
	<-b.Exited()

	p = harness.NewPool(harness.WarmConfig{MaxWarmPerHarness: map[string]int{"agy": 0}})
	c := pooledTurn(t, p, ctx, s)
	if c.Warm() {
		t.Fatal("agy retained with cap 0")
	}
	<-c.Exited()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal(what + ": timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A tool-only ending (commentary, tool, completed, end_turn with no text
// after it) has no answer: the pre-tool commentary is never published.
func TestAgyToolOnlyEndingHasNoAnswer(t *testing.T) {
	s, _ := agySpec(t)
	s.Prompt = "x TOOL TOOLONLY"
	res := agyResult(t, agyStart(t, s))
	if res.Answer != "" || strings.Contains(res.Answer, "Let me check") || !strings.Contains(res.Failure, "without an answer") {
		t.Fatalf("result %+v", res)
	}
}

// Only a bare end_turn hands the turn over to a steer: a bare cancelled,
// refusal or max_tokens ends the request, and a steer whose write began is
// unknown (never accepted, never replayed).
func TestAgyBareStopIsNoHandover(t *testing.T) {
	for _, why := range []string{"cancelled", "refusal", "max_tokens"} {
		t.Run(why, func(t *testing.T) {
			s, _ := agySpec(t)
			s.Prompt = "start WAIT_STEER BARESTOP=" + why
			r := agyStart(t, s)
			waitReady(t, r)
			if got := r.Steer(context.Background(), "s1", "more", nil); got != harness.SteerUnknown {
				t.Fatalf("steer: %s", got)
			}
			if res := agyResult(t, r); res.Failure == "" || res.Answer != "" {
				t.Fatalf("result %+v", res)
			}
		})
	}
}

// A stale session-level update (the previous turn's usage_update or
// session_info_update) is no evidence the prompt was taken, and a prompt
// refused with an RPC error never was: Ready stays open for fallback.
func TestAgyStaleUpdateThenPromptErrorIsNotReady(t *testing.T) {
	s, _ := agySpec(t)
	s.Prompt = "x STALEREJECT"
	r := agyStart(t, s)
	res := agyResult(t, r)
	if res.Ready || !strings.Contains(res.Failure, "refused the request") {
		t.Fatalf("result %+v", res)
	}
	select {
	case <-r.Ready():
		t.Fatal("Ready closed for a refused prompt")
	default:
	}
}

// A resume result must be a JSON object ({} allowed); session/load's may
// also be null. A malformed one is not a verified continuation; an invalid
// conversation id is never sent.
func TestAgyResumeResultValidated(t *testing.T) {
	s, state := agySpec(t)
	first := agyResult(t, agyStart(t, s))
	if first.Failure != "" {
		t.Fatalf("first %+v", first)
	}
	resume := s
	resume.Session = harness.Session{ID: first.SessionID, Resume: true}
	for _, c := range []struct {
		raw  string
		load bool
		ok   bool
	}{{`{}`, false, true}, {`null`, true, true}, {`null`, false, false}, {`"x"`, false, false}, {`[1]`, true, false}, {`{"sessionId":7}`, false, false},
		{`{"sessionId":null}`, false, false}, {`{"sessionId":null}`, true, false}, {`{"sessionId":""}`, false, false}, {`{"sessionId":"` + first.SessionID + `"}`, false, true}} {
		r := resume
		r.Launch.Env = append(slicesClone(r.Launch.Env), "FAKE_AGY_RESUME_RESULT="+c.raw)
		if c.load {
			r.Launch.Env = append(r.Launch.Env, "FAKE_AGY_LOAD=1")
		}
		res := agyResult(t, agyStart(t, r))
		if c.ok != (res.Failure == "" && res.Answer != "") || !c.ok && res.Ready {
			t.Fatalf("%s load=%v: result %+v", c.raw, c.load, res)
		}
	}
	before := len(fakeharness.Inputs(state))
	bad := s
	bad.Session = harness.Session{ID: "not-a-conversation", Resume: true}
	res := agyResult(t, agyStart(t, bad))
	if res.Failure == "" || res.Ready || len(fakeharness.Inputs(state)) != before {
		t.Fatalf("invalid id: result %+v", res)
	}
}

func slicesClone(s []string) []string { return append([]string(nil), s...) }

// A chat stop cancels the request's start context, then the run: on a
// warm worker the session/cancel still reaches agy past the start fence.
func TestAgyWarmChatStopSendsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, state := agySpec(t)
	s.Prompt = "start WAIT_STEER"
	start, stop := context.WithCancel(ctx)
	s.StartContext = start
	r, err := harness.NewPool(harness.WarmConfig{}).Start(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	waitReady(t, r)
	stop()
	r.Cancel()
	if res := agyResult(t, r); !res.Cancelled {
		t.Fatalf("result %+v", res)
	}
	<-r.Exited()
	if _, err := os.Stat(filepath.Join(state, "agy-cancel")); err != nil {
		t.Fatal("no session/cancel after the start fence closed")
	}
}

// One-shot and cap-zero agy runs get the native interrupt too.
func TestAgyOneShotStopSendsCancel(t *testing.T) {
	for _, name := range []string{"one-shot", "cap-zero"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s, state := agySpec(t)
			s.Prompt = "start WAIT_STEER"
			var r *harness.Run
			var err error
			if name == "one-shot" {
				r, err = harness.Start(ctx, s)
			} else {
				r, err = harness.NewPool(harness.WarmConfig{MaxWarmPerHarness: map[string]int{"agy": 0}}).Start(ctx, s)
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.Warm() {
				t.Fatal("retained")
			}
			waitReady(t, r)
			r.Cancel()
			if res := agyResult(t, r); !res.Cancelled {
				t.Fatalf("result %+v", res)
			}
			<-r.Exited()
			if _, err := os.Stat(filepath.Join(state, "agy-cancel")); err != nil {
				t.Fatal("no session/cancel")
			}
		})
	}
}

// A session/new result must name the conversation: null, "" or none is
// not a verified start.
func TestAgyNewSessionIDValidated(t *testing.T) {
	for _, raw := range []string{`{"sessionId":null}`, `{"sessionId":""}`, `{}`} {
		s, _ := agySpec(t)
		s.Launch.Env = append(slicesClone(s.Launch.Env), "FAKE_AGY_NEW_RESULT="+raw)
		if res := agyResult(t, agyStart(t, s)); res.Failure == "" || res.Ready || res.Answer != "" {
			t.Fatalf("%s: result %+v", raw, res)
		}
	}
}

// A limit during the protocol start (agy never answered initialize) ends
// the request provably unsent; one after the prompt went out does not.
func TestAgyLimitBeforePromptIsNotSent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, state := agySpec(t)
	if err := os.WriteFile(filepath.Join(state, "agy-hang-init"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.OneShot, s.Timeout = true, 500*time.Millisecond
	r, err := harness.NewPool(harness.WarmConfig{}).Start(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	res := agyResult(t, r)
	if !res.Cancelled || res.Cause != harness.CauseTimeout || !res.NotSent || res.Ready {
		t.Fatalf("result %+v", res)
	}
	if n := len(fakeharness.Inputs(state)); n != 0 {
		t.Fatalf("%d prompts reached agy", n)
	}
	s.Prompt = "start WAIT_STEER"
	r, err = harness.NewPool(harness.WarmConfig{}).Start(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if res := agyResult(t, r); !res.Cancelled || res.NotSent {
		t.Fatalf("after the prompt: result %+v", res)
	}
}
