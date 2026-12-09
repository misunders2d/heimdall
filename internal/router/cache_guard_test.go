package router

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/fakeharness"
	"github.com/misunders2d/heimdall/internal/harness"
	"github.com/misunders2d/heimdall/internal/scheduler"
)

// Prompt-cache guardrails (owner, 2026-12-06: "cache miss is unacceptable").
// Every engine's session rules (Instructions) must be byte-identical from
// one turn to the next, so the provider keeps the cached prefix and a warm
// worker keeps its launch fingerprint; the native prompt must be the
// person's own words (what the session journal and Memento capture see);
// per-turn facts stay small and go in turn context.
// HARD CAP (owner 2026-12-07): never raise these caps or add always-on text without Sergey's explicit OK; manuals belong in skills.
const (
	maxInstructions = 2176 // bytes (tight ceiling above worst 1488 + ifaceRules 640 = 2128)
	maxTurnContext  = 1024 // bytes, ordinary trusted context (no history, no files)
)

// cacheEngines speak a native context channel, so their prompt is the
// person's text alone. OMP and AGY have no request-local injection: their
// prompt keeps the frame; their Instructions still go natively
// (--append-system-prompt; ACP systemPrompt.append).
var cacheEngines = []string{"pi", "claude", "codex", "omp", "agy"}

func checkCacheTurns(t *testing.T, h string, in []fakeharness.Input, texts ...string) {
	t.Helper()
	if len(in) != len(texts) {
		t.Fatalf("%s: %d inputs, want %d: %+v", h, len(in), len(texts), in)
	}
	for i, x := range in {
		if x.Instructions == "" {
			t.Fatalf("%s turn %d: no session rules", h, i+1)
		}
		if len(x.Instructions) > maxInstructions {
			t.Fatalf("%s turn %d: session rules %d bytes > %d", h, i+1, len(x.Instructions), maxInstructions)
		}
		if x.Instructions != in[0].Instructions {
			t.Fatalf("%s: session rules changed on turn %d (cache miss):\n%q\nvs\n%q", h, i+1, in[0].Instructions, x.Instructions)
		}
		if h == "omp" || h == "agy" {
			if !strings.Contains(x.Text, texts[i]) || strings.Contains(x.Text, "Heimdall jobs:") {
				t.Fatalf("%s turn %d prompt %q", h, i+1, x.Text)
			}
			continue
		}
		if x.Text != texts[i] {
			t.Fatalf("%s turn %d prompt %q, want the person's text %q", h, i+1, x.Text, texts[i])
		}
		if len(x.Context) > maxTurnContext {
			t.Fatalf("%s turn %d: turn context %d bytes > %d: %q", h, i+1, len(x.Context), maxTurnContext, x.Context)
		}
		for _, rule := range []string{"Heimdall jobs:", "Heimdall tasks:", "[Files:", "Slack watches:"} {
			if strings.Contains(x.Context, rule) {
				t.Fatalf("%s turn %d: session rule %q in turn context", h, i+1, rule)
			}
		}
	}
}

func TestCacheStableOwnerTurns(t *testing.T) {
	for _, h := range cacheEngines {
		for name, conv := range map[string]core.ConvKey{"private": ownerDM, "group": group} {
			t.Run(h+"/"+name, func(t *testing.T) {
				e := schedEnv(t, []string{h}, h)
				e.f.files.Store(true)
				e.ask(conv, "hey")
				e.ask(conv, "remind me at 9 to call the supplier")
				checkCacheTurns(t, h, fakeharness.Inputs(e.state), "hey", "remind me at 9 to call the supplier")
				in := fakeharness.Inputs(e.state)
				if !strings.Contains(in[1].Instructions, "Heimdall jobs:") {
					t.Fatalf("%s turn 2 lost the scheduling rules: %q", h, in[1].Instructions)
				}
			})
		}
	}
}

func TestCacheStableEmployeeTurns(t *testing.T) {
	for _, h := range []string{"claude", "codex", "agy"} {
		t.Run(h, func(t *testing.T) {
			if h == "agy" {
				// Employee AGY starts only with its lease (no root here).
				t.Cleanup(harness.StubEmployeeLeases(t.TempDir()))
			}
			e := schedEnv(t, []string{h}, h)
			e.stop()
			e.platform, e.sched.Interfaces = "slack", []string{"slack"}
			dir := t.TempDir()
			for name, data := range map[string]string{"whitelist.json": `{"users":["worker@example.test"]}`, "blacklist.json": `{}`, "admins.json": `{}`, "identities.json": `{}`, "capabilities.json": `{}`} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			e.opt.Access = core.Access{Dir: dir, Mode: core.ModeCorporate}
			e.opt.EmployeeHarnesses = []string{h}
			e.start()
			emp, conv := core.SlackPrincipal("worker@example.test", "TFIXTURE", ""), core.ConvKey{Interface: "slack", Chat: "D7"}
			for _, text := range []string{"hey", "remind me at 9"} {
				e.sendIn(emp, conv, text)
				e.reply()
			}
			checkCacheTurns(t, h, fakeharness.Inputs(e.state), "hey", "remind me at 9")
			if in := fakeharness.Inputs(e.state); !strings.Contains(in[1].Instructions, "Heimdall jobs:") {
				t.Fatalf("employee turn 2 lost the scheduling rules: %q", in[1].Instructions)
			}
		})
	}
}

// A Pi extension command ("/name") that Pi reports as handled starts no
// agent run: the turn must end at once for every caller, not wait for the
// run timeout.
func TestPiHandledCommandEnds(t *testing.T) {
	e := schedEnv(t, []string{"pi"}, "pi")
	// The owner's private chat relays MCP sign-in (its own wording); a group
	// turn has no relay and used to wait for the run timeout.
	for conv, want := range map[core.ConvKey]string{ownerDM: "Native MCP command completed.", group: "Native command handled."} {
		start := time.Now()
		if out := e.ask(conv, "/handled HANDLED"); out.Text != want || time.Since(start) > 10*time.Second {
			t.Fatalf("%v handled command: %q after %s", conv, out.Text, time.Since(start))
		}
		// The worker is still usable afterwards.
		if out := e.ask(conv, "hello"); !strings.Contains(out.Text, "pi#") {
			t.Fatalf("after handled command: %q", out.Text)
		}
	}
}

// HARD CAP (owner 2026-12-07): never raise these caps or add always-on text without Sergey's explicit OK; manuals belong in skills.
// Interfaces keep their PromptNote and ReactionRule within ifaceRules bytes
// (checked in their packages); the rest of the worst-case session rules (an
// owner's private chat with task intake, Slack watches and files) must fit
// the remainder of maxInstructions.
const ifaceRules = 640

func TestInstructionsWorstCaseBudget(t *testing.T) {
	worst := len(scheduler.OwnerNote) + len(scheduler.TaskNote) + len(slackWatchNote("/usr/local/bin/heimdall slack-watch")) + len(filesRule) + 6*len("\n\n")
	if worst+ifaceRules > maxInstructions {
		t.Fatalf("worst-case session rules %d + %d interface bytes > %d", worst, ifaceRules, maxInstructions)
	}
	if n := len(scheduler.Note) + len(filesRule) + 4*len("\n\n"); n+ifaceRules > maxInstructions {
		t.Fatalf("employee session rules %d + %d > %d", n, ifaceRules, maxInstructions)
	}
}
