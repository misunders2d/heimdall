package router

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/fakeharness"
)

// lastInput is the newest native input the fakes recorded.
func lastInput(t *testing.T, e *env) string {
	t.Helper()
	in := fakeharness.Inputs(e.state)
	if len(in) == 0 {
		t.Fatal("no native input recorded")
	}
	return in[len(in)-1].Text
}

// employeeSetup is setup with one whitelisted employee (telegram:7), who
// may use every installed engine. Owners are not admitted there.
func employeeSetup(t *testing.T, order []string, installed ...string) (*env, core.Principal) {
	t.Helper()
	e := setup(t, core.ModeCorporate, order, installed...)
	e.stop()
	dir := t.TempDir()
	for name, data := range map[string]string{"whitelist.json": `{"users":["7"]}`, "blacklist.json": `{}`, "admins.json": `{}`, "identities.json": `{}`, "capabilities.json": `{}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	e.opt.Access = core.Access{Dir: dir, Mode: core.ModeCorporate}
	e.opt.EmployeeHarnesses = installed
	e.start()
	return e, core.Principal{Platform: "telegram", ID: "7"}
}

// An owner's run that Claude's safety check blocked continues, silently, as
// the same turn on the next engine, which is told why and what Claude said.
func TestOwnerRefusalContinuesOnNextEngine(t *testing.T) {
	for _, prompt := range []string{"work DENIAL_SYSTEM", "work DENIAL_RESULT", "work DENIAL_SYSTEM DENIAL_EMPTY"} {
		t.Run(prompt, func(t *testing.T) {
			e := setup(t, core.ModeCorporate, []string{"claude", "omp", "codex"}, "claude", "omp", "codex")
			e.send(owner, "c1", prompt)
			out := e.reply()
			want(t, out, "omp#1 resumed=false", "Heimdall continues this request")
			if strings.Contains(out.Text, "claude#") || strings.Contains(out.Text, "Claude was blocked") {
				t.Fatalf("Claude's answer or a notice delivered: %q", out.Text)
			}
			in := lastInput(t, e)
			if !strings.Contains(in, "blocked by its own safety check on Bash") || !strings.Contains(in, prompt) || strings.Contains(in, "PRIVATE_COMMAND") {
				t.Fatalf("next engine's input: %q", in)
			}
			if !strings.Contains(prompt, "DENIAL_EMPTY") && !strings.Contains(in, "Its last reply, not delivered") {
				t.Fatalf("next engine's input lacks Claude's last reply: %q", in)
			}
			e.noReply(300 * time.Millisecond)
		})
	}
}

// A pin only chooses an owner run's first engine.
func TestOwnerPinnedRefusalStillContinues(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"claude", "omp"}, "claude", "omp")
	e.send(owner, "c1", "!use claude")
	e.reply()
	e.send(owner, "c1", "work DENIAL_SYSTEM")
	want(t, e.reply(), "omp#1", "Heimdall continues this request")
	e.noReply(300 * time.Millisecond)
}

// An owner's run whose engine failed continues on the next engine, after a
// tool ran too and when pinned.
func TestOwnerEngineFailureContinues(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp", "pi", "codex"}, "omp", "pi", "codex")
	e.send(owner, "c1", "x STREAMERR=omp")
	want(t, e.reply(), "pi#1 resumed=false", "x STREAMERR=omp")
	if in := lastInput(t, e); !strings.Contains(in, "Heimdall continues this request") {
		t.Fatalf("continuation prompt %q", in)
	}
	e.send(owner, "c2", "x STREAMERR=omp STREAMERR=pi")
	want(t, e.reply(), "codex#1")
	e.send(owner, "c3", "x STREAMERR=omp TOOLFIRST")
	want(t, e.reply(), "pi#")
	e.send(owner, "c4", "!omp x STREAMERR=omp")
	want(t, e.reply(), "pi#")
	e.noReply(300 * time.Millisecond)
}

// Every engine failing, before or after it started, spends a pass: each
// engine once per pass, a wait between passes, and after 5 passes without
// progress the run's one give-up line.
func TestOwnerEnginePassesGiveUp(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp", "pi", "codex"}, "omp", "pi", "codex")
	e.stop()
	stopOnce.Delete(e.st)
	e.tune = func(r *Router) { r.contBackoff = 20 * time.Millisecond }
	e.start()
	e.send(owner, "c5", "x FAILPRE=omp FAILPOST=pi FAILPOST=codex")
	want(t, e.reply(), "Stopped after 5 tries without progress")
	per := map[string]int{}
	for _, in := range fakeharness.Inputs(e.state) {
		per[in.Harness]++
	}
	if per["omp"] != 5 || per["pi"] != 5 || per["codex"] != 5 {
		t.Fatalf("launches per engine %v, want 5 each (once per pass)", per)
	}
	e.noReply(300 * time.Millisecond)
}

// With no other engine, a refusal ends the run with its one line: the
// blocked engine is never tried again.
func TestOwnerSingleEngineRefusalEndsWithOneLine(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"claude"}, "claude")
	e.send(owner, "c1", "work DENIAL_SYSTEM")
	want(t, e.reply(), "safety check blocked Bash; no other engine was available")
	if in := fakeharness.Inputs(e.state); len(in) != 1 {
		t.Fatalf("attempts %d", len(in))
	}
	e.noReply(300 * time.Millisecond)
}

// A Claude safety refusal hands the same turn to the next engine: one plain
// line, then that engine's answer; Claude's answer is never delivered.
func TestClaudeRefusalFallsBackToNextEngine(t *testing.T) {
	for _, prompt := range []string{"work DENIAL_SYSTEM", "work DENIAL_RESULT", "work DENIAL_SYSTEM DENIAL_EMPTY"} {
		t.Run(prompt, func(t *testing.T) {
			e, emp := employeeSetup(t, []string{"claude", "omp", "codex"}, "claude", "omp", "codex")
			e.sendAs(emp, "-101", prompt)
			out := e.reply()
			if out.Text != "Claude was blocked; finishing with omp. — heimdall" {
				t.Fatalf("notice %q", out.Text)
			}
			out = e.reply()
			want(t, out, "omp#1 resumed=false", "last=\""+prompt+"\"")
			if strings.Contains(out.Text, "claude#") || strings.Contains(out.Text, "(Claude's safety check") {
				t.Fatalf("Claude's answer or note delivered: %q", out.Text)
			}
			if in := lastInput(t, e); !strings.Contains(in, "blocked by its own safety check on Bash") || strings.Contains(in, "PRIVATE_COMMAND") {
				t.Fatalf("next engine's input lacks the note or leaks input: %q", in)
			} else if !strings.Contains(prompt, "DENIAL_EMPTY") && !strings.Contains(in, "Its last reply") {
				t.Fatalf("next engine's input lacks Claude's last reply: %q", in)
			}
			e.noReply(300 * time.Millisecond)
		})
	}
}

// The next engine gets the turn's attachments (built once, never handed over
// twice) and not the files Claude left in the outbox.
func TestClaudeRefusalFallbackKeepsAttachmentsDropsOutbox(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"claude", "omp"}, "claude", "omp")
	e.f.files.Store(true) // an owner run: it continues on omp
	stored := func(name, body string) string {
		p := filepath.Join(e.uploads, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	boss := core.Principal{Platform: "fake", ID: "owner", Name: "owner"}
	e.f.in <- core.Inbound{Conv: core.ConvKey{Interface: "fake", Chat: "c1"}, MsgID: "a1", From: boss, Origin: core.OriginLive, Text: "read DENIAL_SYSTEM DENIAL_EMPTY WRITE@claude=c.txt:x", Attachments: []core.Attachment{
		{Kind: "document", Name: "notes.txt", MIME: "text/plain", Size: 8, Source: "message", Stored: stored("u1", "line one")},
		{Kind: "photo", Name: "photo.png", MIME: "image/png", Size: 10, Source: "message", Stored: stored("u2", "\x89PNG fake")},
	}}
	want(t, e.reply(), "omp#1")
	e.noReply(500 * time.Millisecond) // no file Claude left
	in := fakeharness.Inputs(e.state)
	if len(in) != 2 || in[0].Harness != "claude" || in[1].Harness != "omp" {
		t.Fatalf("inputs %+v", in)
	}
	re := regexp.MustCompile(`path: (\S+-1-notes\.txt)\n`)
	m := re.FindStringSubmatch(in[1].Text)
	if m == nil || !strings.Contains(in[0].Text, m[1]) {
		t.Fatalf("next engine lacks the attachment: %q", in[1].Text)
	}
	if b, err := os.ReadFile(m[1]); err != nil || string(b) != "line one" {
		t.Fatalf("copy: %q %v", b, err)
	}
	if in[1].Images != 1 {
		t.Fatalf("next engine images %d", in[1].Images)
	}
}

// An employee's turn on a chosen engine never switches: one plain line says
// what blocked it.
func TestClaudeRefusalPinnedDoesNotSwitch(t *testing.T) {
	e, emp := employeeSetup(t, []string{"claude", "omp"}, "claude", "omp")
	e.sendAs(emp, "-101", "!claude work DENIAL_SYSTEM")
	out := e.reply()
	want(t, out, "claude#1", "\n\n(Claude's safety check blocked Bash; this conversation is set to that engine, so it was not handed to another)")
	e.sendAs(emp, "-102", "!claude work DENIAL_SYSTEM DENIAL_EMPTY")
	want(t, e.reply(), "⚠ Claude's safety check blocked Bash; this conversation is set to that engine, so it was not handed to another.")
	e.noReply(300 * time.Millisecond)
	for _, in := range fakeharness.Inputs(e.state) {
		if strings.Contains(in.Text, "Note from Heimdall") {
			t.Fatalf("a pinned turn was handed over: %q", in.Text)
		}
	}
}

// An employee falls back only to an engine enabled for employees.
func TestClaudeRefusalEmployeeFallbackOnlyToAllowedEngines(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"claude", "omp", "codex"}, "claude", "omp", "codex")
	e.stop()
	dir := t.TempDir()
	for name, data := range map[string]string{"whitelist.json": `{"users":["7"]}`, "blacklist.json": `{}`, "admins.json": `{}`, "identities.json": `{}`, "capabilities.json": `{}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	e.opt.Access = core.Access{Dir: dir, Mode: core.ModeCorporate}
	e.opt.EmployeeHarnesses = []string{"claude", "codex"}
	e.start()
	e.sendAs(core.Principal{Platform: "telegram", ID: "7"}, "-101", "work DENIAL_SYSTEM")
	if out := e.reply(); out.Text != "Claude was blocked; finishing with codex. — heimdall" {
		t.Fatalf("notice %q", out.Text)
	}
	out := e.reply()
	want(t, out, "codex#1", "role employee")
	if strings.Contains(out.Text, "omp#") || strings.Contains(out.Text, "employee turns") {
		t.Fatalf("employee reached a disabled engine or saw a gate note: %q", out.Text)
	}
}

// A lost provider connection before any tool ran moves an employee's turn
// once; after a tool ran, or on the second engine, it is one plain failure
// message.
func TestStreamErrorFallsBackOnceBeforeTools(t *testing.T) {
	// Employee Pi turns are gated in this environment: codex is next.
	e, emp := employeeSetup(t, []string{"omp", "codex"}, "omp", "codex")
	e.sendAs(emp, "-101", "x STREAMERR=omp")
	if out := e.reply(); out.Text != "omp lost its connection; finishing with codex. — heimdall" {
		t.Fatalf("notice %q", out.Text)
	}
	want(t, e.reply(), "codex#1 resumed=false")
	ins := fakeharness.Inputs(e.state)
	if in := ins[len(ins)-1]; !strings.Contains(in.Text+in.Context, "lost its provider connection before running any tools") { // codex reads notes as context
		t.Fatalf("next engine's input lacks the note: %+v", in)
	}

	// Once per turn: the second engine's drop is reported, not moved on.
	e.sendAs(emp, "-102", "x STREAMERR=omp FAILPOST=codex")
	if out := e.reply(); !strings.HasPrefix(out.Text, "omp lost its connection; finishing with codex.") {
		t.Fatalf("notice %q", out.Text)
	}
	out := e.reply()
	if out.Text != "⚠ codex could not finish this: the engine stopped with an error. Please try again; send reset if it keeps happening." {
		t.Fatalf("failure %q", out.Text)
	}

	// A tool ran: side effects were possible, so no other engine runs it.
	e.sendAs(emp, "-103", "x STREAMERR=omp TOOLFIRST")
	out = e.reply()
	if out.Text != "⚠ omp could not finish this: the connection to the AI service dropped. Please try again; send reset if it keeps happening." {
		t.Fatalf("failure %q", out.Text)
	}
	e.noReply(300 * time.Millisecond)

	// Pinned: no switch either.
	e.sendAs(emp, "-104", "!omp x STREAMERR=omp")
	want(t, e.reply(), "⚠ omp could not finish this: the connection to the AI service dropped.")
	e.noReply(300 * time.Millisecond)
}

func TestPlainFailure(t *testing.T) {
	for in, want := range map[string]string{
		`OMP stopped with "error": The socket connection was closed unexpectedly`: "the connection to the AI service dropped",
		"request timed out after 600s":                                            "the AI service took too long to answer",
		"HTTP 429 rate limit":                                                     "the AI service is busy or unavailable right now",
		"upstream returned 502 bad gateway":                                       "the AI service had an internal error",
		"maximum context length exceeded":                                         "the conversation got too long (send reset to start fresh)",
		"OMP ended before its request settled":                                    "the engine stopped with an error",
	} {
		if got := plainFailure(in); got != want {
			t.Errorf("plainFailure(%q) = %q, want %q", in, got, want)
		}
	}
}
