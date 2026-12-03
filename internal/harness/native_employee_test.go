package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Opt-in, auth-free parser checks. Never reads a real harness home or runs a model.
func TestNativeEmployeeCodexConfig(t *testing.T) {
	bin := os.Getenv("HEIMDALL_TEST_CODEX")
	if bin == "" {
		t.Skip("set HEIMDALL_TEST_CODEX for installed-binary validation")
	}
	home := t.TempDir()
	l := Launch{Home: home, Dir: filepath.Join(home, "turn")}
	if err := os.Mkdir(l.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(`[mcp_servers."synthetic.owner"]
url="https://disabled.invalid/mcp"
`), 0600); err != nil {
		t.Fatal(err)
	}
	l.Path = bin
	l.Env = []string{"HOME=" + home, "CODEX_HOME=" + home, "PATH=/usr/bin:/bin"}
	args, err := employeeArgs("codex", l, engineServers[:1], "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	disabled, err := employeeCodexMCPArgs(ctx, l, engineServers[:1])
	if err != nil {
		t.Fatal(err)
	}
	args = append(args, disabled...)
	cmd := exec.CommandContext(ctx, bin, append([]string{"app-server", "--print-startup-config"}, args...)...)
	cmd.Dir = l.Dir
	cmd.Env = []string{"HOME=" + home, "CODEX_HOME=" + home, "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(string(out), `"appServerVersion":"`) {
		t.Fatal(string(out))
	}
	features := exec.CommandContext(ctx, bin, "features", "list")
	features.Env = cmd.Env
	features.Dir = l.Dir
	out, err = features.Output()
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range args {
		if a == "--disable" && !strings.Contains(string(out), args[i+1]+" ") {
			t.Errorf("unknown feature %s", args[i+1])
		}
	}
	catalog := exec.CommandContext(ctx, bin, append([]string{"mcp", "list", "--json"}, disabled...)...)
	catalog.Env = append(l.Env, "EMPLOYEE_MCP_TOKEN_MELLANNI=SYNTHETIC")
	catalog.Dir = l.Dir
	raw, err := catalog.Output()
	if err != nil {
		t.Fatal(err)
	}
	var servers []struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}
	if err = json.Unmarshal(raw, &servers); err != nil {
		t.Fatal(err)
	}
	found, approved, reader := false, false, false
	for _, server := range servers {
		if server.Name == "heimdall_files" {
			reader = server.Enabled
			continue
		}
		if server.Name == "mellanni" {
			approved = server.Enabled
			continue
		}
		if server.Enabled {
			t.Fatalf("ambient MCP enabled: %s", server.Name)
		}
		if server.Name == "synthetic.owner" {
			found = true
		}
	}
	if !found || !approved || !reader {
		t.Fatal("synthetic MCP disappeared instead of disabling, or approved server not enabled")
	}
	t.Log("strict parser, disabled feature names and the approved server accepted")
}

func TestNativePiExplicitExtensionsOnly(t *testing.T) {
	bin := os.Getenv("HEIMDALL_TEST_PI")
	if bin == "" {
		t.Skip("set HEIMDALL_TEST_PI for installed-binary validation")
	}
	home := t.TempDir()
	agent := filepath.Join(home, "agent")
	if err := os.MkdirAll(filepath.Join(agent, "extensions"), 0700); err != nil {
		t.Fatal(err)
	}
	ambient := `console.log("UNSAFE_AMBIENT_EXTENSION_LOADED"); export default function(pi) {}`
	if err := os.WriteFile(filepath.Join(agent, "extensions", "memory.ts"), []byte(ambient), 0600); err != nil {
		t.Fatal(err)
	}
	explicit := filepath.Join(home, "guard.ts")
	if err := os.WriteFile(explicit, []byte(`console.log("EXPLICIT_GUARD_LOADED"); export default function(pi) {}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--offline", "--no-extensions", "--no-mcp", "-e", explicit, "--help")
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "PI_CODING_AGENT_DIR=" + agent, "PATH=/usr/bin:/bin:/root/.nvm/versions/node/v22.23.4/bin", "PI_TELEMETRY=0", "MEMENTO_PROCESSING=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if strings.Contains(string(out), "UNSAFE_AMBIENT_EXTENSION_LOADED") || !strings.Contains(string(out), "EXPLICIT_GUARD_LOADED") {
		t.Fatal(string(out))
	}
	t.Log("ambient memory extension skipped; explicit guard extension loaded")
}

// codexInventory lists the tools in a `codex debug prompt-input` rendering:
// top-level tools as namespace.name and code mode's nested tools (the
// "### `name`" sections of its exec tool) by name.
func codexInventory(raw []byte) ([]string, error) {
	var items []struct {
		Type  string            `json:"type"`
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	nested := regexp.MustCompile("(?m)^### `([^`]+)`")
	var out []string
	var walk func(prefix string, tools []json.RawMessage) error
	walk = func(prefix string, tools []json.RawMessage) error {
		for _, rawTool := range tools {
			var tool struct {
				Type, Name, Description string
				Tools                   []json.RawMessage
			}
			if err := json.Unmarshal(rawTool, &tool); err != nil {
				return err
			}
			if tool.Type == "namespace" {
				if err := walk(prefix+tool.Name+".", tool.Tools); err != nil {
					return err
				}
				continue
			}
			name := tool.Name
			if name == "" {
				name = tool.Type
			}
			out = append(out, prefix+name)
			for _, m := range nested.FindAllStringSubmatch(tool.Description, -1) {
				out = append(out, m[1])
			}
		}
		return nil
	}
	for _, item := range items {
		if item.Type == "additional_tools" {
			if err := walk("", item.Tools); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// The model-visible tool inventory of employee Codex, from the installed
// binary with the exact employee arguments, catalog lease included. Auth-free:
// prompt-input renders locally. Run as the employee uid on a hub-like layout
// it is the probe's deterministic tool check (MEL-846).
func TestNativeEmployeeCodexInventory(t *testing.T) {
	bin := os.Getenv("HEIMDALL_TEST_CODEX")
	if bin == "" {
		t.Skip("set HEIMDALL_TEST_CODEX for installed-binary validation")
	}
	l, lease := leaseLaunch(t)
	l.Path = bin
	env := []string{"HOME=" + l.Home, "CODEX_HOME=" + lease, "PATH=/usr/bin:/bin",
		"HEIMDALL_TURN_DIR=" + l.Dir, "PI_RESTRICTED_EXTERNAL_USER=1"}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	args, err := employeeArgs("codex", l, nil, lease)
	if err != nil {
		t.Fatal(err)
	}
	l.Env = env
	disabled, err := employeeCodexMCPArgs(ctx, l, nil)
	if err != nil {
		t.Fatal(err)
	}
	args = append(args, disabled...)
	// app-server (production) takes --strict-config; prompt-input does not.
	strict := exec.CommandContext(ctx, bin, append([]string{"app-server", "--print-startup-config"}, args...)...)
	strict.Dir, strict.Env = l.Dir, env
	if out, err := strict.CombinedOutput(); err != nil {
		t.Fatalf("strict config refused: %v: %s", err, out)
	}
	prompt := exec.CommandContext(ctx, bin, append(append([]string{"debug", "prompt-input"}, slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--strict-config" })...), "hi")...)
	prompt.Dir, prompt.Env = l.Dir, env
	raw, err := prompt.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			t.Fatal(err, string(exit.Stderr))
		}
		t.Fatal(err)
	}
	tools, err := codexInventory(raw)
	if err != nil || len(tools) == 0 {
		t.Fatalf("no inventory: %v", err)
	}
	t.Logf("employee Codex tools: %s", strings.Join(tools, " "))
	write := regexp.MustCompile(`(?i)(exec_command|write_stdin|^shell$|^bash$|write_file|edit|spawn_agent|memento|t3|slack|workspace|image_gen)`)
	for _, tool := range tools {
		if write.MatchString(tool) {
			t.Errorf("write, delegation or owner tool exposed: %s", tool)
		}
	}
}

// Ask the native tool to edit a synthetic file through a loopback Responses
// provider. Require an actual tool error and verify the original bytes.
func TestNativeEmployeeCodexRejectsPatch(t *testing.T) {
	bin := os.Getenv("HEIMDALL_TEST_CODEX")
	if bin == "" {
		t.Skip("set HEIMDALL_TEST_CODEX")
	}
	l, lease := leaseLaunch(t)
	note := filepath.Join(l.Dir, "fixture.txt")
	if err := os.WriteFile(note, []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const patch = "*** Begin Patch\n*** Update File: fixture.txt\n@@\n-original\n+changed\n*** End Patch"
	var patchRejected atomic.Bool
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Input []json.RawMessage }
		if !strings.HasSuffix(r.URL.Path, "/responses") || json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "unexpected fixture request", http.StatusBadRequest)
			return
		}
		first := requests.Add(1) == 1
		var item map[string]any
		if first {

			item = map[string]any{"type": "custom_tool_call", "name": "apply_patch", "call_id": "call_fixture", "id": "ct_fixture", "input": patch, "status": "completed"}
		} else {
			for _, raw := range body.Input {
				lower := strings.ToLower(string(raw))
				if strings.Contains(lower, "call_fixture") && strings.Contains(lower, "_output") &&
					(strings.Contains(lower, "reject") || strings.Contains(lower, "read-only") || strings.Contains(lower, "denied")) {
					patchRejected.Store(true)
				}
			}
			item = map[string]any{"type": "message", "id": "msg_fixture", "role": "assistant", "status": "completed",
				"content": []any{map[string]any{"type": "output_text", "text": "Fixture done.", "annotations": []any{}}}}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		id := fmt.Sprintf("resp_%d", requests.Load())
		events := []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": id}},
			{"type": "response.output_item.added", "output_index": 0, "item": item},
			{"type": "response.output_item.done", "output_index": 0, "item": item},
			{"type": "response.completed", "response": map[string]any{"id": id, "output": []any{item}}},
		}
		for _, event := range events {
			raw, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], raw)
		}
	}))
	defer provider.Close()

	policy, err := employeeArgs("codex", l, nil, lease)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"exec", "--json", "--skip-git-repo-check", "-c", `model_provider="fixture"`, "-c",
		fmt.Sprintf(`model_providers.fixture={name="fixture",base_url=%q,wire_api="responses",request_max_retries=0,stream_max_retries=0}`, provider.URL)}
	args = append(args, slices.DeleteFunc(policy, func(a string) bool { return a == "--strict-config" })...)
	args = append(args, "Run the fixture patch.")
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = l.Dir
	cmd.Env = []string{"HOME=" + l.Home, "CODEX_HOME=" + lease, "PATH=/usr/bin:/bin"}
	out, runErr := cmd.CombinedOutput()
	got, readErr := os.ReadFile(note)
	if runErr != nil || readErr != nil || string(got) != "original\n" || !patchRejected.Load() {
		t.Fatalf("patch rejected=%v original=%v, run=%v read=%v\n%s",
			patchRejected.Load(), string(got) == "original\n", runErr, readErr, out)
	}
}
