package harness_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/fakeharness"
	"github.com/misunders2d/heimdall/internal/harness"
)

// Real launches (fake engines speaking each protocol): the engine receives
// the owner's policy and the session rules once, as one string, policy
// first; employee Claude also gets the shared AGENTS.md ahead of both.
func TestPolicyReachesEveryEngineOnce(t *testing.T) {
	const pStart, pEnd, aTop, aBottom, rules = "P-START-51c2", "P-END-0be7", "A-TOP-6e10", "A-BOTTOM-c3f4", "Session rule: synthetic."
	dir := t.TempDir()
	policyPath := filepath.Join(dir, "APPEND_SYSTEM.md")
	if err := os.WriteFile(policyPath, []byte(pStart+"\npolicy body\n"+pEnd+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pol, err := harness.ReadPolicy(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	agents := filepath.Join(dir, "AGENTS.md")
	if err := os.WriteFile(agents, []byte(aTop+"\nshared\n"+aBottom+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	defer harness.SetSharedAgentsPath(agents)()
	for _, c := range []struct {
		h    string
		role core.Role
	}{{"pi", core.RoleOwner}, {"omp", core.RoleOwner}, {"claude", core.RoleOwner}, {"codex", core.RoleOwner}, {"claude", core.RoleEmployee}, {"codex", core.RoleEmployee}} {
		t.Run(c.h+"/"+string(c.role), func(t *testing.T) {
			bin, state := fakeharness.Install(t, c.h)
			l := launch(t, bin, c.h, true)
			capture := filepath.Join(t.TempDir(), "capture.json")
			l.Env = append(l.Env, "FAKE_CAPTURE_LAUNCH="+capture)
			who := protocolCaller
			who.Role = c.role
			sess := harness.Session{ID: harness.NewSessionID(c.h)}
			for turn := 1; turn <= 2; turn++ {
				r, err := harness.Start(context.Background(), harness.Spec{Harness: c.h, Prompt: "synthetic", Instructions: rules, Policy: pol, Session: sess, Launch: l, Caller: who})
				if err != nil {
					t.Fatal(err)
				}
				res := r.Result()
				<-r.Exited()
				if res.Failure != "" || res.Answer == "" {
					t.Fatal(res)
				}
				raw, err := os.ReadFile(capture)
				if err != nil {
					t.Fatal(err)
				}
				var got struct {
					Args          []string
					PolicySession string `json:"policy_session"`
					PolicyCodex   string `json:"policy_codex"`
				}
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				args := strings.Join(got.Args, " ")
				flags := strings.Count(args, "--append-system-prompt")
				in := fakeharness.Inputs(state)
				if len(in) == 0 {
					t.Fatal("no input recorded")
				}
				text := in[len(in)-1].Instructions
				want := pol.Text + "\n\n" + rules
				if c.h == "claude" && c.role == core.RoleEmployee {
					want = aTop + "\nshared\n" + aBottom + "\n\n" + want
				}
				if text != want {
					t.Fatalf("turn %d rules %q, want %q", turn, text, want)
				}
				for _, m := range []string{pStart, pEnd, rules} {
					if strings.Count(text, m) != 1 || strings.Count(args, m) > 1 {
						t.Fatalf("%q not exactly once", m)
					}
				}
				switch c.h {
				case "codex":
					if flags != 0 || strings.Contains(args, pStart) {
						t.Fatalf("codex policy outside developerInstructions: %q", args)
					}
					// No marker and no shell_environment_policy override:
					// developerInstructions replace config.toml's own.
					if got.PolicyCodex != "" || strings.Contains(args, "shell_environment_policy") {
						t.Fatalf("codex marker %q or shell_environment_policy override: %q", got.PolicyCodex, args)
					}
				default:
					if flags != 1 {
						t.Fatalf("%d --append-system-prompt flags", flags)
					}
				}
				if c.h == "claude" {
					if strings.Count(args, "--system-prompt-snapshot off --exclude-dynamic-system-prompt-sections") != 1 {
						t.Fatalf("claude Plan A flags missing: %q", args)
					}
					if c.role == core.RoleOwner && got.PolicySession != sess.ID || c.role == core.RoleEmployee && got.PolicySession != "" {
						t.Fatalf("claude policy session marker %q for session %q", got.PolicySession, sess.ID)
					}
					if c.role == core.RoleEmployee && (!strings.Contains(args, "--restricted") || !strings.Contains(args, "--strict-mcp-config") || !strings.Contains(args, "--disallowedTools")) {
						t.Fatalf("employee Claude restrictions lost: %q", args)
					}
				} else if got.PolicySession != "" {
					t.Fatal("policy session marker on", c.h)
				}
				sess = harness.Session{ID: res.SessionID, Resume: true}
			}
		})
	}
}

// Employee Claude always carries the shared AGENTS.md (it reads no
// CLAUDE.md), with or without the owner's policy, and fails closed without
// a readable one.
func TestPolicyEmployeeClaudeNeedsAgents(t *testing.T) {
	for name, pol := range map[string]harness.PolicySnapshot{"policy": {Text: "p", Hash: "h"}, "no policy": {}} {
		t.Run(name, func(t *testing.T) {
			restore := harness.SetSharedAgentsPath(filepath.Join(t.TempDir(), "missing"))
			bin, state := fakeharness.Install(t, "claude")
			l := launch(t, bin, "claude", true)
			who := protocolCaller
			who.Role = core.RoleEmployee
			spec := harness.Spec{Harness: "claude", Prompt: "synthetic", Policy: pol, Session: harness.Session{ID: harness.NewSessionID("claude")}, Launch: l, Caller: who}
			r, err := harness.Start(context.Background(), spec)
			restore()
			if err == nil {
				r.Cancel()
				t.Fatal("employee Claude launched without AGENTS.md")
			}
			agents := filepath.Join(t.TempDir(), "AGENTS.md")
			if err := os.WriteFile(agents, []byte("A-TOP-91d2\nshared\n"), 0600); err != nil {
				t.Fatal(err)
			}
			defer harness.SetSharedAgentsPath(agents)()
			if r, err = harness.Start(context.Background(), spec); err != nil {
				t.Fatal(err)
			}
			res := r.Result()
			<-r.Exited()
			if res.Failure != "" {
				t.Fatal(res)
			}
			in := fakeharness.Inputs(state)
			if len(in) == 0 || !strings.HasPrefix(in[len(in)-1].Instructions, "A-TOP-91d2\nshared") {
				t.Fatalf("employee Claude rules without AGENTS.md: %+v", in)
			}
		})
	}
}
