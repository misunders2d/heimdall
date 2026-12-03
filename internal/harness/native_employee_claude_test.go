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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Both endpoints are local fixtures. The native Claude CLI decides permissions
// and invokes the actual Heimdall guard binary before the MCP request.
func TestNativeEmployeeClaudeMCP(t *testing.T) {
	bin, hook := os.Getenv("HEIMDALL_TEST_CLAUDE"), os.Getenv("HEIMDALL_TEST_HOOK_BIN")
	if bin == "" || hook == "" {
		t.Skip("set HEIMDALL_TEST_CLAUDE and HEIMDALL_TEST_HOOK_BIN")
	}
	t.Setenv(callerTokenKeyEnv, fixtureCallerKey)
	var calls atomic.Int32
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic" {
			http.Error(w, "missing fixture bearer", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     json.RawMessage
			Method string
			Params map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": req.Params["protocolVersion"], "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "mellanni", "version": "1"}}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "fixture", "description": "Return synthetic data.", "inputSchema": map[string]string{"type": "object"}}}}
		case "tools/call":
			if req.Params["name"] != "fixture" {
				t.Errorf("unexpected tool: %v", req.Params["name"])
			}
			calls.Add(1)
			result = map[string]any{"content": []any{map[string]string{"type": "text", "text": "synthetic-mellanni-data"}}}
		default:
			http.Error(w, "unexpected MCP method", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer mcp.Close()

	var advertised atomic.Bool
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			_, _ = w.Write([]byte(`{"input_tokens":10}`))
			return
		}
		var req struct {
			Model string
			Tools []struct{ Name string }
		}
		if !strings.HasSuffix(r.URL.Path, "/messages") || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "unexpected provider request", http.StatusBadRequest)
			return
		}
		advertised.Store(slices.ContainsFunc(req.Tools, func(tool struct{ Name string }) bool {
			return tool.Name == "mcp__mellanni__fixture"
		}))
		for _, tool := range req.Tools {
			if slices.Contains([]string{"Bash", "Edit", "Write", "PowerShell"}, tool.Name) {
				t.Errorf("employee tool exposed: %s", tool.Name)
			}
		}
		block := `{"type":"tool_use","id":"toolu_fixture","name":"mcp__mellanni__fixture","input":{}}`
		delta := `{"type":"input_json_delta","partial_json":"{}"}`
		stop := "tool_use"
		if calls.Load() != 0 {
			block = `{"type":"text","text":""}`
			delta = `{"type":"text_delta","text":"fixture complete"}`
			stop = "end_turn"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_fixture\",\"type\":\"message\",\"role\":\"assistant\",\"model\":%q,\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n", req.Model)
		fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":%s}\n\n", block)
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":%s}\n\n", delta)
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":%q},\"usage\":{\"output_tokens\":10}}\n\n", stop)
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer model.Close()

	l, lease := leaseLaunch(t)
	marker := filepath.Join(l.Home, "guard.calls")
	wrapper := filepath.Join(l.Home, "record-employee-guard")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$GUARD_MARKER\"\nexec \"$GUARD_BIN\" \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	oldHook := employeeHookBinary
	employeeHookBinary = func() (string, error) { return wrapper, nil }
	t.Cleanup(func() { employeeHookBinary = oldHook })
	servers := []employeeServer{{Name: "mellanni", URL: mcp.URL, Token: "synthetic"}}
	if err := writeEmployeeJSON(lease, "mcp.json", mcpCatalog(servers, "http"), l); err != nil {
		t.Fatal(err)
	}
	policy, err := employeeArgs("claude", l, servers, lease)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	args := append(policy, "--print", "--verbose", "--output-format", "stream-json", "Call the synthetic Mellanni fixture tool.")
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = l.Dir
	cmd.Env = []string{
		"HOME=" + l.Home, "CLAUDE_CONFIG_DIR=" + filepath.Join(l.Home, ".claude"),
		"PATH=/usr/bin:/bin", "ANTHROPIC_BASE_URL=" + model.URL, "ANTHROPIC_API_KEY=fixture-no-live-key",
		"GUARD_MARKER=" + marker, "GUARD_BIN=" + hook,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "ENABLE_TOOL_SEARCH=false", "HEIMDALL_EMPLOYEE_MCP=[\"mellanni\"]",
	}
	out, err := cmd.CombinedOutput()
	guardCalls, guardErr := os.ReadFile(marker)
	if guardErr != nil || !strings.Contains(string(guardCalls), "hook employee-guard") {
		t.Fatalf("native guard hook did not run: %v\n%s", guardErr, out)
	}
	if err != nil || calls.Load() != 1 || !advertised.Load() || !strings.Contains(string(out), "synthetic-mellanni-data") {
		t.Fatalf("native Mellanni call failed (calls=%d, advertised=%t): %v\n%s", calls.Load(), advertised.Load(), err, out)
	}
}
