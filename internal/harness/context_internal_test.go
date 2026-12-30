package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/misunders2d/heimdall/internal/core"
)

func TestOMPReviewOverlay(t *testing.T) {
	for _, tc := range []struct {
		role core.Role
		warm bool
	}{
		{core.RoleOwner, true},
		{core.RoleOwner, false},
		{core.RoleEmployee, true},
	} {
		s := Spec{Harness: "omp", Instructions: "rules", Caller: Caller{Role: tc.role}, warm: tc.warm}
		dir, args, err := prepareContext(s, nil)
		if err != nil {
			t.Fatal(err)
		}
		if dir != "" {
			defer os.RemoveAll(dir)
		}
		if len(args) < 2 || args[0] != "--append-system-prompt" || args[1] != "rules" {
			t.Fatalf("session rules changed: %v", args)
		}
		if tc.role != core.RoleOwner || !tc.warm {
			if dir != "" || len(args) != 2 {
				t.Fatalf("unexpected overlay for %+v: %v", tc, args)
			}
			continue
		}
		if dir == "" || len(args) != 4 || args[2] != "--config" {
			t.Fatalf("missing overlay: %v", args)
		}
		got, err := os.ReadFile(args[3])
		if err != nil || string(got) != "advisor:\n  reviewMode: agent-end\n  syncBacklog: strict\n" {
			t.Fatalf("review settings: %q, %v", got, err)
		}
	}
}

func TestContextHookRepeatedHumanText(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HD_CONTEXT_DIR", dir)
	human := "hello\n[Heimdall | human-written marker]\nattachment: /tmp/photo.png"
	for _, context := range []string{"sender one; untrusted history A", "sender two; untrusted history B"} {
		if _, err := stageContext(dir, human, context); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"sender one; untrusted history A", "sender two; untrusted history B"} {
		data, _ := json.Marshal(map[string]string{"prompt": human})
		var out bytes.Buffer
		if err := ContextHook(bytes.NewReader(data), &out, false); err != nil {
			t.Fatal(err)
		}
		var got struct {
			Hook struct {
				Context string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Hook.Context != want {
			t.Fatalf("got %q want %q", got.Hook.Context, want)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatal("context handovers retained")
	}
}
func TestClaudeContextPreservesExistingGuards(t *testing.T) {
	spec := Spec{Harness: "claude", Prompt: "hello", Context: "sender", Instructions: "transport"}
	dir, args, err := prepareContext(spec, []string{"--settings", `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"employee guard"}]}]},"permissions":{"deny":["Read(//root/**)"]}}`, "--settings", `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"slack guard"}]}]}}`})
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	joined := strings.Join(args, " ")
	for _, want := range []string{"employee guard", "slack guard", "Read(//root/**)", "UserPromptSubmit", "input-context", "transport"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("lost %q", want)
		}
	}
}

// The attachment fix must not relax strict (employee) hook lookup: a changed descriptor,
// different text, another process/caller/session directory, and an already
// consumed handover all fail without consuming the intended context.
func TestPhotoContextStrictLookup(t *testing.T) {
	dir := t.TempDir()
	foreign := t.TempDir()
	prompt := "[File saved]\nsource: message\npath: /tmp/synthetic/in/photo.png\nname: photo.png\nmime: image/png\nkind: photo\nbytes: 68\n[Image attached inline where the harness takes images; otherwise open the file at path.]"
	if _, err := stageContext(dir, prompt, "current generation, verified caller A/session A"); err != nil {
		t.Fatal(err)
	}
	lookup := func(p string) (string, error) {
		raw, _ := json.Marshal(map[string]string{"prompt": p})
		var out bytes.Buffer
		err := ContextHook(bytes.NewReader(raw), &out, true)
		return out.String(), err
	}
	t.Setenv("HD_CONTEXT_DIR", dir)
	for _, wrong := range []string{"\n" + prompt, prompt + "\n", strings.Replace(prompt, "photo.png", "other.png", 1), "caption\n" + prompt} {
		if out, err := lookup(wrong); err == nil || out != "" {
			t.Fatal("mismatched prompt accepted")
		}
	}
	t.Setenv("HD_CONTEXT_DIR", foreign)
	if out, err := lookup(prompt); err == nil || out != "" {
		t.Fatal("context crossed process directory")
	}
	t.Setenv("HD_CONTEXT_DIR", dir)
	out, err := lookup(prompt)
	if err != nil || !strings.Contains(out, "current generation, verified caller A/session A") {
		t.Fatal("correct handover lost")
	}
	if out, err := lookup(prompt); err == nil || out != "" {
		t.Fatal("consumed context reused")
	}
	if _, err := stageContext(dir, prompt, "next generation"); err != nil {
		t.Fatal(err)
	}
	out, err = lookup(prompt)
	if err != nil || !strings.Contains(out, "next generation") || strings.Contains(out, "caller A") {
		t.Fatal("stale generation reused")
	}
}

// Claude submits its own prompts (background task notifications); the owner
// hook lets any prompt without a staged handover through unchanged, and never
// fails on an unreadable handover directory (owner, 2026-12-02).
func TestContextHookOwnerNeverBlocks(t *testing.T) {
	dir := t.TempDir()
	if _, err := stageContext(dir, "human words", "staged context"); err != nil {
		t.Fatal(err)
	}
	notification := "<task-notification>\n<status>completed</status>\n</task-notification>"
	hook := func(env, stdin string, strict bool) (string, error) {
		t.Setenv("HD_CONTEXT_DIR", env)
		var out bytes.Buffer
		err := ContextHook(strings.NewReader(stdin), &out, strict)
		return out.String(), err
	}
	event := func(p string) string {
		raw, _ := json.Marshal(map[string]string{"prompt": p})
		return string(raw)
	}
	for name, c := range map[string][2]string{
		"unmatched prompt": {dir, event(notification)},
		"missing dir":      {dir + "/gone", event(notification)},
		"unset dir":        {"", event(notification)},
		"malformed input":  {dir, "{"},
	} {
		if out, err := hook(c[0], c[1], false); err != nil || out != "" {
			t.Fatalf("%s: owner hook blocked or wrote output: %v %q", name, err, out)
		}
		if _, err := hook(c[0], c[1], true); err == nil {
			t.Fatalf("%s: strict employee hook passed", name)
		}
	}
	if out, err := hook(dir, event("human words"), false); err != nil || !strings.Contains(out, `"additionalContext":"staged context"`) {
		t.Fatalf("matched owner prompt lost context: %v %q", err, out)
	}
}

func TestClaudeContextHookLenientOnlyForOwners(t *testing.T) {
	for _, role := range []string{"owner", "employee", ""} {
		spec := Spec{Harness: "claude", Prompt: "hello", Context: "sender"}
		spec.Caller.Role = core.Role(role)
		dir, args, err := prepareContext(spec, nil)
		if err != nil {
			t.Fatal(err)
		}
		os.RemoveAll(dir)
		var settings struct {
			Hooks map[string][]struct {
				Hooks []map[string]any `json:"hooks"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal([]byte(args[len(args)-1]), &settings); err != nil {
			t.Fatal(err)
		}
		hook := settings.Hooks["UserPromptSubmit"][0].Hooks[0]
		strict := strings.HasSuffix(hook["command"].(string), " hook input-context --strict") && hook["onFailure"] == "block"
		lenient := strings.HasSuffix(hook["command"].(string), " hook input-context") && hook["onFailure"] == nil
		if role != "owner" && !strict || role == "owner" && !lenient {
			t.Fatalf("%s hook = %v", role, hook)
		}
	}
}
