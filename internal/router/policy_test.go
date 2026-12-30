package router

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/fakeharness"
	"github.com/misunders2d/heimdall/internal/harness"
)

const (
	routerPolicyStart = "OWNER-POLICY-START-3d9a"
	routerPolicyEnd   = "OWNER-POLICY-END-a71c"
)

// policyEnv runs the router with the owner's policy file at path.
func policyEnv(t *testing.T, h string, body string) (*env, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "APPEND_SYSTEM.md")
	writeRouterPolicy(t, path, body)
	e := schedEnv(t, []string{h}, h)
	e.stop()
	p, err := harness.NewPolicy(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.opt.Policy = p
	e.start()
	return e, path
}

func writeRouterPolicy(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	// A distinct mtime even on coarse-grained filesystems.
	at := time.Now().Add(time.Duration(len(body)) * time.Second)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func policyBody(v string) string {
	return routerPolicyStart + "\npolicy version " + v + "\n" + routerPolicyEnd + "\n"
}

func policyBinding(t *testing.T, e *env, h string) (id, policy string) {
	t.Helper()
	id, _, err := e.st.Session(ownerDM, tgOwner.Key(), h)
	if err != nil {
		t.Fatal(err)
	}
	if policy, err = e.st.SessionPolicy(ownerDM, tgOwner.Key(), h); err != nil {
		t.Fatal(err)
	}
	return id, policy
}

// Both engines can retain the first policy across a resume.
func TestPolicyThreadFollowsPolicy(t *testing.T) {
	for _, h := range []string{"codex", "omp"} {
		t.Run(h, func(t *testing.T) {
			e, path := policyEnv(t, h, policyBody("1"))
			v1, _ := harness.ReadPolicy(path)
			e.ask(ownerDM, "hey")
			first, stored := policyBinding(t, e, h)
			if first == "" || stored != v1.Hash {
				t.Fatalf("session %q policy %q, want %q", first, stored, v1.Hash)
			}
			e.ask(ownerDM, "again")
			if id, stored := policyBinding(t, e, h); id != first || stored != v1.Hash {
				t.Fatalf("unchanged policy rotated the thread: %q -> %q (%q)", first, id, stored)
			}
			writeRouterPolicy(t, path, policyBody("2"))
			v2, _ := harness.ReadPolicy(path)
			e.ask(ownerDM, "after the edit")
			second, stored := policyBinding(t, e, h)
			if second == first || stored != v2.Hash {
				t.Fatalf("policy edit kept thread %q (%q -> %q)", second, stored, v2.Hash)
			}
			e.ask(ownerDM, "and again")
			if id, stored := policyBinding(t, e, h); id != second || stored != v2.Hash {
				t.Fatalf("new thread not resumed: %q -> %q", second, id)
			}
			in := fakeharness.Inputs(e.state)
			last := in[len(in)-1].Instructions
			if !strings.HasPrefix(last, routerPolicyStart) || strings.Count(last, routerPolicyStart) != 1 || strings.Count(last, routerPolicyEnd) != 1 || !strings.Contains(last, "policy version 2") || !strings.Contains(last, "Heimdall jobs:") {
				t.Fatalf("session instructions %q", last)
			}
		})
	}
}

// A thread from before the policy was configured (no recorded hash)
// starts fresh once; then it resumes.
func TestPolicyPreCutoverThreadRotates(t *testing.T) {
	for _, h := range []string{"codex", "omp"} {
		t.Run(h, func(t *testing.T) {
			e := schedEnv(t, []string{h}, h)
			e.ask(ownerDM, "before")
			old, stored := policyBinding(t, e, h)
			if old == "" || stored != "" {
				t.Fatalf("pre-cutover binding %q %q", old, stored)
			}
			e.stop()
			path := filepath.Join(t.TempDir(), "APPEND_SYSTEM.md")
			writeRouterPolicy(t, path, policyBody("1"))
			p, err := harness.NewPolicy(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			e.opt.Policy = p
			e.start()
			e.ask(ownerDM, "after")
			fresh, stored := policyBinding(t, e, h)
			if fresh == old || stored != p.Current().Hash {
				t.Fatalf("pre-cutover thread resumed: %q -> %q (%q)", old, fresh, stored)
			}
			e.ask(ownerDM, "next")
			if id, _ := policyBinding(t, e, h); id != fresh {
				t.Fatalf("post-cutover thread not resumed: %q -> %q", fresh, id)
			}
		})
	}
}

// Removing policy_file starts a fresh thread too: a resumed thread
// would keep the removed policy in its instructions.
func TestPolicyRemovalRotates(t *testing.T) {
	for _, h := range []string{"codex", "omp"} {
		t.Run(h, func(t *testing.T) {
			e, _ := policyEnv(t, h, policyBody("1"))
			e.ask(ownerDM, "with policy")
			old, stored := policyBinding(t, e, h)
			if old == "" || stored == "" {
				t.Fatalf("binding %q %q", old, stored)
			}
			e.stop()
			e.opt.Policy = nil
			e.start()
			e.ask(ownerDM, "policy removed")
			fresh, stored := policyBinding(t, e, h)
			if fresh == old || stored != "" {
				t.Fatalf("removed policy resumed thread %q -> %q (%q)", old, fresh, stored)
			}
			in := fakeharness.Inputs(e.state)
			if last := in[len(in)-1].Instructions; strings.Contains(last, routerPolicyStart) {
				t.Fatalf("removed policy still sent: %q", last)
			}
			e.ask(ownerDM, "next")
			if id, _ := policyBinding(t, e, h); id != fresh {
				t.Fatalf("policy-free thread not resumed: %q -> %q", fresh, id)
			}
		})
	}
}

// Claude sees an updated --append-system-prompt on --resume (Plan A,
// proven on 2.1.337); Pi builds its system prompt at launch. A
// policy edit replaces the warm worker but keeps the clean session.
func TestPolicyEditKeepsSession(t *testing.T) {
	for _, h := range []string{"claude", "pi"} {
		t.Run(h, func(t *testing.T) {
			e, path := policyEnv(t, h, policyBody("1"))
			e.ask(ownerDM, "hey")
			first, _, _ := e.st.Session(ownerDM, tgOwner.Key(), h)
			e.ask(ownerDM, "same policy")
			if id, _, _ := e.st.Session(ownerDM, tgOwner.Key(), h); id != first {
				t.Fatalf("session rotated without a policy edit: %q -> %q", first, id)
			}
			writeRouterPolicy(t, path, policyBody("2"))
			e.ask(ownerDM, "after the edit")
			if id, _, _ := e.st.Session(ownerDM, tgOwner.Key(), h); id != first {
				t.Fatalf("session rotated on a policy edit: %q -> %q", first, id)
			}
			// The replaced worker's exit leaves the session clean and resumable.
			e.ask(ownerDM, "next turn")
			if id, clean, _ := e.st.Session(ownerDM, tgOwner.Key(), h); id != first || !clean {
				t.Fatalf("session after the edit's next turn: %q clean=%v, want %q", id, clean, first)
			}
			in := fakeharness.Inputs(e.state)
			if got := in[len(in)-1].Instructions; !strings.HasPrefix(got, routerPolicyStart) || !strings.Contains(got, "policy version 2") || strings.Count(got, routerPolicyStart) != 1 || strings.Count(got, routerPolicyEnd) != 1 {
				t.Fatalf("rules after the edit %q", got)
			}
		})
	}
}

// AGY loads the owner's files itself (its GEMINI.md includes the policy):
// Heimdall never adds the policy, not in its prompt and not anywhere else.
// Its session rules still go natively (systemPrompt.append), once.
func TestPolicyNeverReachesAGY(t *testing.T) {
	e, _ := policyEnv(t, "agy", policyBody("1"))
	e.ask(ownerDM, "hey")
	in := fakeharness.Inputs(e.state)
	if len(in) == 0 {
		t.Fatal("no agy input")
	}
	for _, x := range in {
		if strings.Contains(x.Text, routerPolicyStart) || strings.Contains(x.Instructions, routerPolicyStart) || strings.Contains(x.Context, routerPolicyStart) {
			t.Fatalf("policy reached agy: %+v", x)
		}
		if x.Instructions == "" || strings.Contains(x.Text, x.Instructions) {
			t.Fatalf("agy session rules not native: %+v", x)
		}
	}
}
