package harness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

type toolRecord struct {
	ID, Name, Args string
	Done           bool
	Aborted        bool `json:",omitempty"`
	Failed         bool `json:",omitempty"` // a completed result that reports a tool error
	At             time.Time
}

func claudeToolPath(l Launch, id string) string {
	return filepath.Join(l.Home, ".local", "state", "heimdall", "sessions", "claude", id, "tools.jsonl")
}

// ClaudeToolRecord is a synchronous native hook. A start is on disk before
// Claude can run the tool. Store metadata only; never return tool decisions.
func ClaudeToolRecord(in io.Reader, path string) error {
	var e struct {
		Event     string          `json:"hook_event_name"`
		ID        string          `json:"tool_use_id"`
		Input     json.RawMessage `json:"tool_input"`
		Name      string          `json:"tool_name"`
		Interrupt bool            `json:"is_interrupt"`
	}
	if err := json.NewDecoder(in).Decode(&e); err != nil {
		return err
	}
	if e.ID == "" || !toolName(e.Name) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	record := toolRecord{ID: e.ID, Name: e.Name, Args: toolArgs(e.Input), At: time.Now()}
	record.Aborted = e.Event == "PostToolUseFailure" && e.Interrupt
	record.Done = !record.Aborted && (e.Event == "PostToolUse" || e.Event == "PostToolUseFailure")
	record.Failed = record.Done && e.Event == "PostToolUseFailure"
	if err := json.NewEncoder(f).Encode(record); err != nil {
		return err
	}
	return f.Sync()
}

// Keep locators and operation names. Shell operands, text bodies and
// arbitrary tool input can contain credentials or private content.
func toolArgs(raw json.RawMessage) string {
	var encoded string
	if json.Unmarshal(raw, &encoded) == nil {
		raw = json.RawMessage(encoded)
	}
	var args map[string]string
	_ = json.Unmarshal(raw, &args)
	var parts []string
	for _, key := range []string{"action", "file_path", "filePath", "path", "repository", "repo", "branch", "ref", "channel", "target", "workdir"} {
		value := args[key]
		if toolName(value) && core.SanitizeNativeError(value, "") == value {
			parts = append(parts, key+"="+value)
			if len(parts) == 2 {
				break
			}
		}
	}
	if len(parts) < 2 {
		cmd := args["command"]
		if cmd == "" {
			cmd = args["cmd"]
		}
		if words := strings.Fields(cmd); len(words) > 0 && toolName(words[0]) {
			program := filepath.Base(words[0])
			if core.SanitizeNativeError(program, "") == program {
				parts = append(parts, "cmd="+program)
			}
		}
	}
	return strings.Join(parts, ", ")
}

func toolName(name string) bool {
	return name != "" && len(name) <= 128 && strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./:-") == ""
}

type nativeToolStatus struct {
	Aborted, Canceled, Cancelled bool
	Status                       string
}

func (s nativeToolStatus) interrupted() bool {
	switch s.Status {
	case "aborted", "canceled", "cancelled", "interrupted":
		return true
	}
	return s.Aborted || s.Canceled || s.Cancelled
}

// Some engines record a synthetic text result so the provider accepts the
// history. Match their interruption markers, not arbitrary failure output.
func abortResultText(raw json.RawMessage, match func(string) bool) bool {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return match(strings.TrimSpace(text))
	}
	var blocks []struct{ Type, Text string }
	if json.Unmarshal(raw, &blocks) == nil {
		for _, b := range blocks {
			if (b.Type == "text" || b.Type == "input_text") && match(strings.TrimSpace(b.Text)) {
				return true
			}
		}
	}
	return false
}

func codexToolAbort(text string) bool {
	// Codex tools/parallel.rs emits these abort results. History repair
	// also uses the plain "aborted" placeholder for an unmatched call.
	if first, rest, ok := strings.Cut(text, "\n"); ok && strings.HasPrefix(first, "Wall time: ") {
		return rest == "aborted by user"
	}
	return text == "aborted" || text == "aborted before dispatch" ||
		text == "aborted by user" || strings.HasPrefix(text, "aborted by user after ")
}

// codexToolFailed matches Codex's completed-with-error results: a failed
// script, or a command that exited non-zero. Text is the only per-call
// signal: Codex's rollout output carries no success flag, and the
// structured status of its item_completed events is keyed by item IDs that
// do not match the call IDs (checked on 0.173.0). A failure this misses
// counts as progress, which only resets the run's no-progress count.
var codexToolFailed = regexp.MustCompile(`^Script failed\b|Process exited with code [1-9]|"exit_code":\s*[1-9]`).MatchString

// schedulerConfirmed: Codex records an MCP result as its text only
// ("Wall time: …\nOutput:\n<body>", checked on its current rollouts), so a
// heimdall_scheduler call succeeded only when the body is the control's
// result without an error.
func schedulerConfirmed(raw json.RawMessage) bool {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return false
	}
	if first, rest, ok := strings.Cut(text, "\n"); ok && strings.HasPrefix(first, "Wall time: ") {
		text = strings.TrimPrefix(rest, "Output:\n")
	}
	var r struct {
		Changed *bool
		Error   string
	}
	return json.Unmarshal([]byte(strings.TrimSpace(text)), &r) == nil && r.Changed != nil && r.Error == ""
}

func ompToolAbort(text string) bool {
	return text == "Tool execution was aborted" || text == "Command aborted" ||
		text == "[Command cancelled]" || strings.HasPrefix(text, "[Command cancelled]\n") ||
		text == "[Command aborted]" || strings.HasSuffix(text, "\n[Command aborted]")
}

func claudeToolAbort(text string) bool {
	return text == "[Request interrupted by user]" || text == "[Request interrupted by user for tool use]" ||
		strings.HasPrefix(text, "[Tool call interrupted:")
}

// RunRecord is what a continuation needs from an attempt's native session.
type RunRecord struct {
	Path     string   // the reopenable native record, holding this run's input; "" otherwise
	InDoubt  []string // tool calls since the run began with missing or interrupted results (labels, no bodies)
	Progress bool     // a tool call made since the attempt began completed without error
	Done     []string // tool names completed without error since the run began
	Excerpt  string   // the run's last assistant text, at most excerptMax characters
	// Requests are heimdall_scheduler calls in doubt, each its exact request
	// JSON (request_id included): repeated exactly, the scheduler answers
	// with the saved result instead of applying it twice. Never a label.
	Requests []string
}

const (
	excerptMax = 4000
	// requestMax is the scheduler control's request limit
	// (scheduler.ControlMaxBytes): every accepted request replays exactly.
	requestMax = 64 << 10
)

// ReadRunRecord reads an attempt's native session: the run began at run,
// the attempt at attempt.
func ReadRunRecord(name string, l Launch, id string, run, attempt time.Time) RunRecord {
	since := run
	var out RunRecord
	path := SessionPath(name, l, id)
	if (name == "omp" || name == "pi") && path != "" {
		paths, _ := filepath.Glob(filepath.Join(path, "*.jsonl"))
		if len(paths) != 1 {
			return out
		}
		path = paths[0]
	}
	calls := map[string]string{}
	names := map[string]string{}    // call → tool name, for every call since the run began
	requests := map[string]string{} // call → exact heimdall_scheduler request
	recent := map[string]bool{}     // calls made since the attempt began
	var texts []string
	// A completed call is ok or failed (neither in doubt; only ok is
	// progress). An explicit interruption dominates a generic result for the
	// same call: in doubt.
	results := map[string]string{}
	apply := func(t toolRecord) {
		if t.ID == "" {
			return
		}
		if t.Aborted {
			results[t.ID] = "aborted"
		} else if _, recorded := results[t.ID]; t.Done && !recorded && t.Failed {
			results[t.ID] = "failed"
		} else if t.Done && !recorded {
			results[t.ID] = "ok"
		}
		if toolName(t.Name) && !t.At.Before(since) && (t.Args != "" || calls[t.ID] == "") {
			label := t.Name
			if t.Args != "" {
				label += " (" + t.Args + ")"
			}
			calls[t.ID] = label
			names[t.ID] = t.Name
			if !t.At.Before(attempt) {
				recent[t.ID] = true
			}
		}
	}
	request := func(id, name string, at time.Time, input json.RawMessage) {
		if id == "" || at.Before(since) || !strings.Contains(name, "heimdall_scheduler") {
			return
		}
		var encoded string
		if json.Unmarshal(input, &encoded) == nil {
			input = json.RawMessage(encoded)
		}
		var compact bytes.Buffer
		if json.Compact(&compact, input) == nil && compact.Len() <= requestMax {
			requests[id] = compact.String()
		}
	}
	text := func(at time.Time, s string) {
		if s = strings.TrimSpace(s); s != "" && !at.Before(since) {
			texts = append(texts, s)
		}
	}
	result := func(id string, aborted, failed bool) {
		apply(toolRecord{ID: id, Aborted: aborted, Done: !aborted, Failed: failed})
	}
	// The record holds this run's input only if a user input since the run
	// began is in it: a reused session's older history is not enough. Codex
	// writes its AGENTS.md as a user message before any input, so its own
	// user-input event counts there; Claude's meta messages do not.
	hasInput := false
	if name == "claude" {
		readRecord(claudeToolPath(l, id), func(data []byte) {
			var t toolRecord
			if json.Unmarshal(data, &t) == nil {
				apply(t)
			}
		})
	}
	if readRecord(path, func(data []byte) {
		var e struct {
			Type      string
			Timestamp time.Time
			IsMeta    bool
			Message   struct {
				nativeToolStatus
				Role       string
				ToolCallID string
				Content    json.RawMessage
				Details    json.RawMessage
				IsError    bool
			}
			Payload struct {
				nativeToolStatus
				Type, Name, Role string
				Item             struct{ Type string }
				Arguments        json.RawMessage
				Input            json.RawMessage
				Output           json.RawMessage
				Content          json.RawMessage
				CallID           string `json:"call_id"`
			}
		}
		if json.Unmarshal(data, &e) != nil {
			return
		}
		if name == "codex" && e.Type == "event_msg" && (e.Payload.Type == "user_message" || e.Payload.Type == "item_completed" && e.Payload.Item.Type == "UserMessage") {
			hasInput = hasInput || !e.Timestamp.Before(since)
		}
		if name == "codex" && e.Type == "response_item" {
			switch e.Payload.Type {
			case "function_call", "custom_tool_call":
				args := e.Payload.Arguments
				if len(args) == 0 {
					args = e.Payload.Input
				}
				apply(toolRecord{ID: e.Payload.CallID, Name: e.Payload.Name, Args: toolArgs(args), At: e.Timestamp})
				request(e.Payload.CallID, e.Payload.Name, e.Timestamp, args)
			case "message":
				if e.Payload.Role == "assistant" {
					var blocks []struct{ Type, Text string }
					_ = json.Unmarshal(e.Payload.Content, &blocks)
					for _, b := range blocks {
						if b.Type == "output_text" || b.Type == "text" {
							text(e.Timestamp, b.Text)
						}
					}
				}
			case "function_call_output", "custom_tool_call_output":
				p := e.Payload
				// A scheduler call's error result carries no failure text Codex
				// marks: only a confirmed success takes it out of doubt.
				failed := abortResultText(p.Output, codexToolFailed) || requests[p.CallID] != "" && !schedulerConfirmed(p.Output)
				result(p.CallID, p.interrupted() || abortResultText(p.Output, codexToolAbort), failed)
			}
		}
		hasInput = hasInput || name != "codex" && e.Message.Role == "user" && !e.IsMeta && !e.Timestamp.Before(since)
		if e.Message.Role == "toolResult" {
			m := e.Message
			var details nativeToolStatus
			_ = json.Unmarshal(m.Details, &details)
			result(m.ToolCallID, m.interrupted() || details.interrupted() || m.IsError && abortResultText(m.Content, ompToolAbort), m.IsError)
		}
		var blocks []struct {
			nativeToolStatus
			Type, ID, Name   string
			Text             string
			Input, Arguments json.RawMessage
			Content          json.RawMessage
			ToolUseID        string `json:"tool_use_id"`
			IsError          bool   `json:"is_error"`
		}
		_ = json.Unmarshal(e.Message.Content, &blocks)
		for _, b := range blocks {
			switch b.Type {
			case "text":
				if e.Message.Role == "assistant" {
					text(e.Timestamp, b.Text)
				}
			case "toolCall", "tool_use":
				input := b.Arguments
				if len(input) == 0 {
					input = b.Input
				}
				apply(toolRecord{ID: b.ID, Name: b.Name, Args: toolArgs(input), At: e.Timestamp})
				request(b.ID, b.Name, e.Timestamp, input)
			case "tool_result":
				result(b.ToolUseID, b.interrupted() || b.IsError && abortResultText(b.Content, claudeToolAbort), b.IsError)
			}
		}
	}) && hasInput {
		out.Path = path
	}
	for id, name := range names {
		switch results[id] {
		case "ok":
			if !slices.Contains(out.Done, name) {
				out.Done = append(out.Done, name)
			}
			out.Progress = out.Progress || recent[id]
		case "failed":
			// A scheduler call's error may come after its commit (a lost
			// reply): it stays in doubt, its exact request replayable.
			if r := requests[id]; r != "" {
				out.Requests = append(out.Requests, r)
			}
		default:
			if r := requests[id]; r != "" {
				out.Requests = append(out.Requests, r)
			}
		}
	}
	slices.Sort(out.Done)
	slices.Sort(out.Requests)
	maps.DeleteFunc(calls, func(id, _ string) bool { return results[id] == "ok" || results[id] == "failed" })
	out.InDoubt = slices.Sorted(maps.Values(calls))
	excerpt := []rune(strings.Join(texts, "\n\n"))
	if len(excerpt) > excerptMax {
		excerpt = append([]rune("…"), excerpt[len(excerpt)-excerptMax+1:]...)
	}
	out.Excerpt = string(excerpt)
	return out
}

// A trailing partial JSON row after a kill is rejected by the decoder.
func readRecord(path string, read func([]byte)) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		data, err := r.ReadBytes('\n')
		if len(data) != 0 {
			read(data)
		}
		if err != nil {
			return err == io.EOF
		}
	}
}
