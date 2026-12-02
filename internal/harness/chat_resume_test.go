package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestChatResumeRecordPairsNativeToolCallsAndResults(t *testing.T) {
	const old = "2026-01-01T00:00:00Z"
	const recent = "2026-01-02T00:00:00Z"
	const session = "12345678-aaaa-1234-aaaa-123456789abc"
	since, _ := time.Parse(time.RFC3339, recent)
	for _, tc := range []struct {
		name, path string
		record     string
	}{
		{"omp", ".local/state/heimdall/sessions/omp/" + session + "/native.jsonl", `{"type":"message","timestamp":"OLD","message":{"role":"assistant","content":[{"type":"toolCall","id":"old","name":"oldTool"}]}}
{"type":"message","timestamp":"RECENT","message":{"role":"user","content":"go"}}
{"type":"message","timestamp":"RECENT","message":{"role":"assistant","content":[{"type":"toolCall","id":"finished","name":"read"},{"type":"toolCall","id":"open","name":"write","arguments":{"path":"notes.txt","content":"omit this"}}]}}
{"type":"message","timestamp":"RECENT","message":{"role":"toolResult","toolCallId":"finished"}}
{"type":"partial"`},
		{"codex", ".codex/sessions/2026/01/02/rollout-" + session + ".jsonl", `{"type":"response_item","timestamp":"OLD","payload":{"type":"function_call","call_id":"old","name":"oldTool"}}
{"type":"event_msg","timestamp":"RECENT","payload":{"type":"item_completed","item":{"type":"UserMessage"}}}
{"type":"response_item","timestamp":"RECENT","payload":{"type":"function_call","call_id":"finished","name":"read"}}
{"type":"response_item","timestamp":"RECENT","payload":{"type":"function_call","call_id":"open","name":"write","arguments":"{\"path\":\"notes.txt\",\"content\":\"omit this\"}"}}
{"type":"response_item","timestamp":"RECENT","payload":{"type":"function_call_output","call_id":"finished"}}
`},
		{"claude", ".claude/projects/work/" + session + ".jsonl", `{"type":"assistant","timestamp":"OLD","message":{"role":"assistant","content":[{"type":"tool_use","id":"old","name":"oldTool"}]}}
{"type":"assistant","timestamp":"RECENT","message":{"role":"assistant","content":[{"type":"tool_use","id":"finished","name":"read"},{"type":"tool_use","id":"open","name":"write","input":{"file_path":"notes.txt","content":"omit this"}}]}}
{"type":"user","timestamp":"RECENT","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"finished"}]}}
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := Launch{Home: t.TempDir()}
			path := filepath.Join(l.Home, tc.path)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			content := strings.NewReplacer("OLD", old, "RECENT", recent).Replace(tc.record)
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			arg := "path"
			if tc.name == "claude" {
				arg = "file_path"
			}
			if got, tools := chatResumeRecord(tc.name, l, session, since); got != path || !slices.Equal(tools, []string{"write (" + arg + "=notes.txt)"}) {
				t.Fatalf("record %q tools %v", got, tools)
			}
		})
	}
}

func TestClaudeJournalRecordsToolsWithoutAResumableSession(t *testing.T) {
	l := Launch{Home: t.TempDir()}
	const id = "12345678-aaaa-1234-aaaa-123456789abc"
	path := claudeToolPath(l, id)
	since := time.Now()
	for _, event := range []string{
		`{"hook_event_name":"PreToolUse","tool_use_id":"open","tool_name":"Bash","tool_input":{"command":"git merge private-argument","workdir":"/scratch/repo"}}`,
		`{"hook_event_name":"PreToolUse","tool_use_id":"complete","tool_name":"Read"}`,
		`{"hook_event_name":"PostToolUseFailure","tool_use_id":"complete","tool_name":"Read"}`,
	} {
		if err := ClaudeToolRecord(strings.NewReader(event), path); err != nil {
			t.Fatal(err)
		}
	}
	if record, tools := chatResumeRecord("claude", l, id, since); record != "" || !slices.Equal(tools, []string{"Bash (workdir=/scratch/repo, cmd=git)"}) {
		t.Fatalf("record %q tools %v", record, tools)
	}
	if data, err := os.ReadFile(path); err != nil || strings.Contains(string(data), "private-argument") {
		t.Fatalf("non-metadata tool journal: %v", err)
	}
}

func TestChatResumeRecordKeepsAbortedToolResultsInDoubt(t *testing.T) {
	const id = "12345678-aaaa-1234-aaaa-123456789abc"
	for _, tc := range []struct {
		name, path, record string
		hooks              []string
	}{
		{"omp", ".local/state/heimdall/sessions/omp/" + id + "/native.jsonl", `{"type":"message","message":{"role":"user","content":"go"}}
{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"call","name":"write"},{"type":"toolCall","id":"marker","name":"bash"},{"type":"toolCall","id":"finished","name":"read"}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"call","aborted":true}}
{"type":"message","message":{"role":"toolResult","toolCallId":"marker","isError":true,"content":[{"type":"text","text":"partial output\n\n[Command aborted]"}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"finished","isError":true,"content":[{"type":"text","text":"file not found"}]}}
`, nil},
		{"codex", ".codex/sessions/2026/01/02/rollout-" + id + ".jsonl", `{"type":"event_msg","payload":{"type":"user_message"}}
{"type":"response_item","payload":{"type":"function_call","call_id":"call","name":"write"}}
{"type":"response_item","payload":{"type":"function_call_output","call_id":"call","output":"Wall time: 1.2 seconds\naborted by user"}}
{"type":"response_item","payload":{"type":"custom_tool_call","call_id":"marker","name":"bash"}}
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"marker","output":[{"type":"input_text","text":"aborted by user after 1.2s"}]}}
{"type":"response_item","payload":{"type":"function_call","call_id":"finished","name":"read"}}
{"type":"response_item","payload":{"type":"function_call_output","call_id":"finished","output":"Error: file not found"}}
`, nil},
		{"claude", ".claude/projects/work/" + id + ".jsonl", `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"marker","name":"bash"},{"type":"tool_use","id":"finished","name":"read"}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call","is_error":true,"content":"generic failure"},{"type":"tool_result","tool_use_id":"marker","is_error":true,"content":"[Request interrupted by user for tool use]"},{"type":"tool_result","tool_use_id":"finished","is_error":true,"content":"file not found"}]}}
`, []string{
			`{"hook_event_name":"PreToolUse","tool_use_id":"call","tool_name":"write"}`,
			`{"hook_event_name":"PostToolUseFailure","tool_use_id":"call","tool_name":"write","is_interrupt":true}`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := Launch{Home: t.TempDir()}
			path := filepath.Join(l.Home, tc.path)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.record), 0600); err != nil {
				t.Fatal(err)
			}
			for _, event := range tc.hooks {
				if err := ClaudeToolRecord(strings.NewReader(event), claudeToolPath(l, id)); err != nil {
					t.Fatal(err)
				}
			}
			if record, actions := chatResumeRecord(tc.name, l, id, time.Time{}); record != path || !slices.Equal(actions, []string{"bash", "write"}) {
				t.Fatalf("record %q, calls in doubt %v", record, actions)
			}
		})
	}
}

// A reused session whose older history is all there is (a crash after the
// run bound it, before its input arrived) is not reopened: the next attempt
// gets the original request again. Codex's AGENTS.md user message, written
// at thread start before any input, and Claude's meta messages are not it.
func TestRunRecordNeedsThisRunsInput(t *testing.T) {
	const session = "12345678-aaaa-1234-aaaa-123456789abc"
	since, _ := time.Parse(time.RFC3339, "2026-01-02T00:00:00Z")
	for _, tc := range []struct{ name, path, record string }{
		{"pi", ".local/state/heimdall/sessions/pi/" + session + "/native.jsonl", `{"type":"message","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"earlier"}}
{"type":"message","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}
`},
		{"codex", ".codex/sessions/2026/01/01/rollout-" + session + ".jsonl", `{"type":"event_msg","timestamp":"2026-01-01T00:00:00Z","payload":{"type":"item_completed","item":{"type":"UserMessage"}}}
{"type":"response_item","timestamp":"2026-01-01T00:00:01Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}}
{"type":"response_item","timestamp":"2026-01-02T00:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions"}]}}
`},
		{"claude", ".claude/projects/work/" + session + ".jsonl", `{"type":"user","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"earlier"}}
{"type":"user","timestamp":"2026-01-02T00:00:01Z","isMeta":true,"message":{"role":"user","content":"Caveat: local command"}}
{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}
`},
	} {
		l := Launch{Home: t.TempDir()}
		path := filepath.Join(l.Home, tc.path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(tc.record), 0600); err != nil {
			t.Fatal(err)
		}
		if r := ReadRunRecord(tc.name, l, session, since, since); r.Path != "" {
			t.Fatalf("%s: old history reopened as this run's: %+v", tc.name, r)
		}
		if r := ReadRunRecord(tc.name, l, session, since.AddDate(0, 0, -2), since); r.Path != path {
			t.Fatalf("%s: the run's own input not found: %+v", tc.name, r)
		}
	}
}

// A scheduler call that returned an error may have committed before its
// reply was lost: it stays in doubt with its exact request.
func TestRunRecordKeepsFailedSchedulerCallInDoubt(t *testing.T) {
	const id = "12345678-aaaa-1234-aaaa-123456789abc"
	l := Launch{Home: t.TempDir()}
	path := filepath.Join(l.Home, ".claude/projects/work/"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	record := `{"type":"assistant","timestamp":"2026-01-02T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"lost","name":"mcp__heimdall__heimdall_scheduler","input":{"action":"pause","id":"j1","request_id":"pause-7"}}]}}
{"type":"user","timestamp":"2026-01-02T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"lost","is_error":true,"content":"scheduler control: connection reset"}]}}
`
	if err := os.WriteFile(path, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	r := ReadRunRecord("claude", l, id, time.Time{}, time.Time{})
	if want := []string{`{"action":"pause","id":"j1","request_id":"pause-7"}`}; !slices.Equal(r.Requests, want) || r.Progress {
		t.Fatalf("record %+v, want requests %q", r, want)
	}
}

func chatResumeRecord(name string, l Launch, id string, since time.Time) (string, []string) {
	r := ReadRunRecord(name, l, id, since, since)
	return r.Path, r.InDoubt
}

// A heimdall_scheduler call whose result never arrived is kept as its exact
// compact request JSON, request_id included, so the next engine can repeat
// it exactly (the scheduler then answers with the saved result).
func TestRunRecordKeepsExactSchedulerRequestInDoubt(t *testing.T) {
	const id = "12345678-aaaa-1234-aaaa-123456789abc"
	l := Launch{Home: t.TempDir()}
	path := filepath.Join(l.Home, ".codex/sessions/2026/01/02/rollout-"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	record := `{"type":"response_item","timestamp":"2026-01-02T00:00:00Z","payload":{"type":"function_call","call_id":"done","name":"mcp__heimdall__heimdall_scheduler","arguments":"{\"action\": \"list\"}"}}
{"type":"response_item","timestamp":"2026-01-02T00:00:00Z","payload":{"type":"function_call_output","call_id":"done","output":"Wall time: 0.0100 seconds\nOutput:\n{\"reply\":\"No jobs.\",\"changed\":false}"}}
{"type":"response_item","timestamp":"2026-01-02T00:00:01Z","payload":{"type":"function_call","call_id":"lost","name":"mcp__heimdall__heimdall_scheduler","arguments":"{\"action\": \"pause\", \"id\": \"j1\", \"request_id\": \"pause-7\"}"}}
`
	if err := os.WriteFile(path, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	r := ReadRunRecord("codex", l, id, time.Time{}, time.Time{})
	if want := []string{`{"action":"pause","id":"j1","request_id":"pause-7"}`}; !slices.Equal(r.Requests, want) {
		t.Fatalf("requests %q, want %q", r.Requests, want)
	}
}

// Codex records a heimdall_scheduler error result (the reply lost after a
// commit) as plain text, no failure marker: the call stays in doubt with
// its exact request unless the result confirms success.
func TestCodexSchedulerErrorResultStaysInDoubt(t *testing.T) {
	const id = "12345678-aaaa-1234-aaaa-123456789abc"
	l := Launch{Home: t.TempDir()}
	path := filepath.Join(l.Home, ".codex/sessions/2026/01/02/rollout-"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	record := `{"type":"response_item","timestamp":"2026-01-02T00:00:00Z","payload":{"type":"function_call","call_id":"ok","namespace":"mcp__heimdall","name":"heimdall_scheduler","arguments":"{\"action\": \"pause\", \"id\": \"j0\", \"request_id\": \"pause-6\"}"}}
{"type":"response_item","timestamp":"2026-01-02T00:00:00Z","payload":{"type":"function_call_output","call_id":"ok","output":"Wall time: 0.0100 seconds\nOutput:\n{\"reply\":\"Paused.\",\"changed\":true}"}}
{"type":"response_item","timestamp":"2026-01-02T00:00:01Z","payload":{"type":"function_call","call_id":"lost","namespace":"mcp__heimdall","name":"heimdall_scheduler","arguments":"{\"action\": \"pause\", \"id\": \"j1\", \"request_id\": \"pause-7\"}"}}
{"type":"response_item","timestamp":"2026-01-02T00:00:02Z","payload":{"type":"function_call_output","call_id":"lost","output":"Wall time: 0.0100 seconds\nOutput:\n{\"changed\":false,\"error\":\"unexpected EOF\"}"}}
`
	if err := os.WriteFile(path, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	r := ReadRunRecord("codex", l, id, time.Time{}, time.Time{})
	if want := []string{`{"action":"pause","id":"j1","request_id":"pause-7"}`}; !slices.Equal(r.Requests, want) || !slices.Equal(r.Done, []string{"heimdall_scheduler"}) {
		t.Fatalf("record %+v, want requests %q", r, want)
	}
}

func TestClaudeRunRecordKeepsExactSchedulerRequestInDoubt(t *testing.T) {
	const id = "12345678-aaaa-1234-aaaa-123456789abc"
	l := Launch{Home: t.TempDir()}
	path := filepath.Join(l.Home, ".claude/projects/work/"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	record := `{"type":"assistant","timestamp":"2026-01-02T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"lost","name":"mcp__heimdall__heimdall_scheduler","input":{"action":"pause","id":"j1","request_id":"pause-7"}}]}}
`
	if err := os.WriteFile(path, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	r := ReadRunRecord("claude", l, id, time.Time{}, time.Time{})
	if want := []string{`{"action":"pause","id":"j1","request_id":"pause-7"}`}; !slices.Equal(r.Requests, want) {
		t.Fatalf("requests %q, want %q", r.Requests, want)
	}
}

// A completed tool call that reports an error is neither progress nor in
// doubt: only successful results count as progress.
func TestRunRecordToolErrorsAreNotProgress(t *testing.T) {
	const id = "12345678-aaaa-1234-aaaa-123456789abc"
	l := Launch{Home: t.TempDir()}
	path := filepath.Join(l.Home, ".codex/sessions/2026/01/02/rollout-"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	failed := `{"type":"response_item","timestamp":"2026-01-02T00:00:00Z","payload":{"type":"function_call","call_id":"a","name":"exec_command","arguments":"{}"}}
{"type":"response_item","timestamp":"2026-01-02T00:00:00Z","payload":{"type":"function_call_output","call_id":"a","output":"Process exited with code 1\nOutput:\nno"}}
{"type":"response_item","timestamp":"2026-01-02T00:00:00Z","payload":{"type":"custom_tool_call","call_id":"b","name":"exec","input":"x"}}
{"type":"response_item","timestamp":"2026-01-02T00:00:00Z","payload":{"type":"custom_tool_call_output","call_id":"b","output":[{"type":"input_text","text":"Script failed\nWall time 1.0 seconds\nOutput:\n"}]}}
`
	if err := os.WriteFile(path, []byte(failed), 0600); err != nil {
		t.Fatal(err)
	}
	if r := ReadRunRecord("codex", l, id, time.Time{}, time.Time{}); r.Progress || len(r.Done) != 0 || len(r.InDoubt) != 0 {
		t.Fatalf("errors counted: %+v", r)
	}
	ok := failed + `{"type":"response_item","timestamp":"2026-01-02T00:00:01Z","payload":{"type":"function_call","call_id":"c","name":"exec_command","arguments":"{}"}}
{"type":"response_item","timestamp":"2026-01-02T00:00:01Z","payload":{"type":"function_call_output","call_id":"c","output":"Process exited with code 0\nOutput:\nyes"}}
`
	if err := os.WriteFile(path, []byte(ok), 0600); err != nil {
		t.Fatal(err)
	}
	if r := ReadRunRecord("codex", l, id, time.Time{}, time.Time{}); !r.Progress || !slices.Equal(r.Done, []string{"exec_command"}) {
		t.Fatalf("success not counted: %+v", r)
	}
	claude := filepath.Join(l.Home, ".claude/projects/work/"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(claude), 0700); err != nil {
		t.Fatal(err)
	}
	record := `{"type":"assistant","timestamp":"2026-01-02T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"e","name":"Bash","input":{}}]}}
{"type":"user","timestamp":"2026-01-02T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"e","is_error":true,"content":"exit 1"}]}}
`
	if err := os.WriteFile(claude, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	if r := ReadRunRecord("claude", l, id, time.Time{}, time.Time{}); r.Progress || len(r.InDoubt) != 0 {
		t.Fatalf("claude error counted: %+v", r)
	}
}

// Every request the scheduler control accepts replays exactly: a 16000-byte
// definition (the control's limit) survives the record.
func TestRunRecordKeepsLargeSchedulerRequest(t *testing.T) {
	const id = "12345678-aaaa-1234-aaaa-123456789abc"
	l := Launch{Home: t.TempDir()}
	path := filepath.Join(l.Home, ".codex/sessions/2026/01/02/rollout-"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	prompt := strings.Repeat("\"", 7000) // escaped twice in the native record
	req, _ := json.Marshal(map[string]any{"action": "create", "request_id": "big-1", "definition": map[string]string{"name": "big", "prompt": prompt}})
	args, _ := json.Marshal(string(req))
	line, _ := json.Marshal(map[string]any{"type": "response_item", "timestamp": "2026-01-02T00:00:01Z", "payload": map[string]any{"type": "function_call", "call_id": "lost", "name": "mcp__heimdall__heimdall_scheduler", "arguments": json.RawMessage(args)}})
	if err := os.WriteFile(path, append(line, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	r := ReadRunRecord("codex", l, id, time.Time{}, time.Time{})
	if len(r.Requests) != 1 || r.Requests[0] != string(req) {
		t.Fatalf("large request lost: %d request(s)", len(r.Requests))
	}
}
