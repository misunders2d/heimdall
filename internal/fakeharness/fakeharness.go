// Package fakeharness provides test doubles for the native harness CLIs. Each
// fake speaks its harness's real protocol (Pi/OMP RPC, Claude stream-json,
// Codex app-server JSON-RPC, AGY ACP) and keeps session state on
// disk, so the adapters and the router run unchanged against them.
//
// Behaviour is driven by words in the prompt, scoped to one harness where
// noted (NAME is the harness name):
//
//	FAILPRE=NAME   exit with an error before the turn is ready
//	FAILPOST=NAME  exit with an error after the turn is ready
//	DOWN           exit 127 before the turn is ready while STATE/down exists
//	STREAMERR=NAME (pi/omp) after the turn is ready, end the answer with
//	               stopReason "error": the socket connection closed;
//	               TOOLFIRST runs a bash tool before that
//	AUTHERR=NAME   (pi/omp) after the turn is ready, end the answer with
//	               stopReason "error": the provider sign-in expired
//	HANGTERM       wait before ready, recording SIGTERM (NOTERM ignores it)
//	TERMRESULT     (omp) start a tool and emit an aborted result on SIGTERM
//	HANGPRE=NAME   create STATE/hang-pre and hang before the turn is ready
//	BADLINE=NAME   before the turn is ready, send an unreadable protocol
//	               line, then stay 1 s with STATE/lingering present and
//	               exit with an error
//	EARLYRESULT    (claude) report a result before replaying the prompt
//	EARLYASK       (claude) ask for approval before replaying the prompt
//	WAIT_STEER     wait for steering input until one contains FINISH (10s cap;
//	               none when the prompt holds FINISH); STEERFAIL=NAME then
//	               exits with an error
//	NOACK          (in a pi/omp steer) take the steer, create STATE/steer-held
//	               and never acknowledge it
//	SLEEP          stay busy for 30 seconds
//	ASK_HUMAN      request native approval/input
//	SIGNIN_NEEDED  (pi/omp) run a google_gmail_search tool whose result is
//	               the employee Google runtime's auth_needed (an ordinary
//	               result, isError false), then answer normally
//	SLOWACK        (pi/omp) take each steer 1 s after it arrived
//	STEERREPLY     (pi/omp) before taking each steer, give the input before
//	               it its own final text, "reply N: LAST LINE", as OMP
//	               answers the prompt and then each steer
//	STEERLATE      (claude) take the first steer only after the prompt's
//	               result, as Claude's next turn in the stream; that turn
//	               then hangs (LATEHANG), exits 4 (LATECRASH), ends with an
//	               error result (LATEFAIL), asks for approval (LATEASK) or
//	               exits 0 without a result (LATEEXIT)
//	FINALFIRST     (codex) complete a final answer, "early answer: LAST
//	               LINE", before taking steers, as Codex can before it
//	               completes the turn
//	LINGER=SECONDS keep running that long after the final answer, with
//	               STATE/lingering present; a fake started meanwhile
//	               creates STATE/overlap. SIGTERM then creates
//	               STATE/terminated and exits, unless NOTERM ignores it
//
//	SAY=BASE64     answer exactly the decoded text (standard encoding)
//	WRITE64=NAME:BASE64 save NAME in the outbox with the decoded content
//	WRITE@H=NAME:TEXT as WRITE=, only in harness H
//	SETTLE_LATER   (omp one-shot) report session settlement after the prompt result
//	T3SEND=BASE64  (claude) before answering, report a native
//	               mcp__t3__t3_thread_send tool call (or the decoded
//	               JSON's "tool"): its "args" as its input, "result" as its tool_result content
//	               and "error" as is_error; an args "message" of
//	               "{MESSAGE}" is the prompt's text between BEGIN MESSAGE
//	               and END MESSAGE, copied as a model would
//	CONTROL=BASE64 before answering, start this binary as a child stdio MCP
//	               server (FAKE_CONTROL_MCP=$FAKE_CONTROL_SOCKET), call its
//	               heimdall_scheduler tool with the decoded arguments and
//	               append the tool's text to STATE/control.jsonl
//
// The answer reports: NAME#TURN resumed=BOOL steers=N mem=ENV head="FIRST LINE" frame="FIRST HEIMDALL FRAME LINE" last="LAST LINE" ext="IDENTITY" home="HOME"
// where IDENTITY lists the PI_EXTERNAL_*, A2A_CALLER_*, PI_RESTRICTED_* and
// PI_TRANSPORT_CHILD variables the process received, sorted.
package fakeharness

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	envName  = "FAKE_HARNESS_NAME"
	envState = "FAKE_HARNESS_STATE"
)

// Main runs a fake harness and exits when this test binary was started as
// one; otherwise it returns. Call it first in TestMain.
func Main() {
	name := os.Getenv(envName)
	if name == "" {
		return
	}
	if len(os.Args) > 3 && os.Args[1] == "mcp" && os.Args[2] == "list" {
		fmt.Println(`[{"name":"unexpected-owner-server"}]`)
		os.Exit(0)
	}
	if len(os.Args) > 3 && os.Args[1] == "mcp" && os.Args[2] == "get" {
		fmt.Fprintln(os.Stderr, "No MCP server named 'slack' found.")
		os.Exit(1)
	}
	if capture := os.Getenv("FAKE_CAPTURE_LAUNCH"); capture != "" {
		inherited := []string{} // HEIMDALL_* variables other than the turn's own
		for _, kv := range os.Environ() {
			if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "HEIMDALL_") && k != "HEIMDALL_TURN_DIR" && k != "HEIMDALL_CALLER_CAPABILITIES" {
				inherited = append(inherited, k)
			}
		}
		data, _ := json.Marshal(map[string]any{"heimdall": inherited, "turn_dir": os.Getenv("HEIMDALL_TURN_DIR"), "capabilities": os.Getenv("HEIMDALL_CALLER_CAPABILITIES"), "args": os.Args[1:], "oauth": os.Getenv("MCP_OAUTH_DIR"), "servers": os.Getenv("PI_MCP_OAUTH_SERVERS"), "client": os.Getenv("SLACK_CLIENT_ID"), "secret": os.Getenv("SLACK_CLIENT_SECRET"), "memory": os.Getenv("MEMENTO_PROCESSING"), "restricted": os.Getenv("PI_RESTRICTED_EXTERNAL_USER"), "policy_session": os.Getenv("HEIMDALL_POLICY_SESSION"), "policy_codex": os.Getenv("HEIMDALL_POLICY_CODEX")})
		_ = os.WriteFile(capture, data, 0600)
	}
	f := &fake{name: name, state: os.Getenv(envState), in: bufio.NewScanner(os.Stdin), out: json.NewEncoder(os.Stdout), instructions: arg("--append-system-prompt")}
	f.in.Buffer(make([]byte, 1<<20), 8<<20)
	if _, err := os.Stat(filepath.Join(f.state, "lingering")); err == nil {
		_ = os.WriteFile(filepath.Join(f.state, "overlap"), nil, 0o600)
	}
	if os.Getenv("FAKE_WARM") == "1" && name != "agy" {
		f.warm()
		os.Exit(0)
	}
	switch name {
	case "pi", "omp":
		f.piRPC()
	case "claude":
		f.claude()
	case "codex":
		f.codex()
	case "agy":
		f.agy()
	default:
		fmt.Fprintln(os.Stderr, "fake: unknown harness", name)
		os.Exit(2)
	}
	f.linger()
	os.Exit(0)
}

// Install writes executable wrappers named after each harness into a new
// directory and returns it. The wrappers re-run this test binary as a fake.
func Install(t testing.TB, names ...string) (bin, state string) {
	t.Helper()
	bin, state = t.TempDir(), t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		script := fmt.Sprintf("#!/bin/sh\nexport %s=%s %s=%q\nexec %q \"$@\"\n", envName, n, envState, state, self)
		if err := os.WriteFile(filepath.Join(bin, n), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin, state
}

type fake struct {
	emitMu sync.Mutex

	name, state          string
	in                   *bufio.Scanner
	out                  *json.Encoder
	prompt               string
	metadata             string
	inputContext         string
	instructions         string // launch session instructions: --append-system-prompt or Codex developerInstructions
	hookContextDelivered bool
	turn                 int
	resumed              bool
	steers               []string
}

func (f *fake) emit(v any) { f.emitMu.Lock(); defer f.emitMu.Unlock(); _ = f.out.Encode(v) }

// record appends one input the harness received (kind "prompt" or "steer")
// to STATE/inputs.jsonl, for tests that check the whole text.
func (f *fake) record(kind, text string, images int) {
	if f.name == "pi" || f.name == "claude" {
		f.inputContext = ""
		dir := os.Getenv("HD_CONTEXT_DIR")
		if f.name == "claude" && os.Getenv("FAKE_CONTEXT_HOOK") == "1" {
			// Claude Code 2.1.319's bm(content) projects array text with
			// ks(content, "\n").trim(); scalar text is unchanged. This
			// fixture uses one text block, matching claudeUser.
			prompt := text
			if images > 0 && os.Getenv("FAKE_CLAUDE_NATIVE_PROMPT") == "1" {
				prompt = strings.TrimSpace(prompt)
			}
			f.inputContext, f.hookContextDelivered = invokeContextHook(prompt)
		} else if dir != "" {
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if !strings.HasSuffix(entry.Name(), ".json") {
					continue
				}
				path := filepath.Join(dir, entry.Name())
				raw, _ := os.ReadFile(path)
				var data struct{ Prompt, Context string }
				if json.Unmarshal(raw, &data) == nil && data.Prompt == text {
					f.inputContext = data.Context
					os.Remove(path)
					break
				}
			}
		}
		if kind == "prompt" {
			f.metadata = f.inputContext
		} else {
			f.metadata += "\n" + f.inputContext
		}
	}

	if kind == "prompt" && strings.Contains(text, "LINGER=") {
		// Before any answer: the process is lingering until it exits.
		_ = os.WriteFile(filepath.Join(f.state, "lingering"), nil, 0o600)
	}
	file, err := os.OpenFile(filepath.Join(f.state, "inputs.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	_ = json.NewEncoder(file).Encode(Input{Harness: f.name, Kind: kind, Text: text, Images: images, Context: f.inputContext, Instructions: f.instructions, HookContext: f.hookContextDelivered})
}

// Input is one recorded harness input.
type Input struct {
	Harness      string `json:"harness"`
	Kind         string `json:"kind"`
	Text         string `json:"text"`
	Images       int    `json:"images"`
	Context      string `json:"context,omitempty"`
	Instructions string `json:"instructions,omitempty"`
	HookContext  bool   `json:"hook_context,omitempty"`
}

// Inputs reads the inputs recorded in state, oldest first.
func Inputs(state string) []Input {
	raw, _ := os.ReadFile(filepath.Join(state, "inputs.jsonl"))
	var out []Input
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var in Input
		if json.Unmarshal([]byte(line), &in) == nil {
			out = append(out, in)
		}
	}
	return out
}

func (f *fake) read() (map[string]any, bool) {
	for f.in.Scan() {
		var m map[string]any
		if json.Unmarshal(f.in.Bytes(), &m) == nil {
			if m["method"] == "thread/start" || m["method"] == "thread/resume" {
				params, _ := m["params"].(map[string]any)
				f.instructions, _ = params["developerInstructions"].(string)
			}
			if m["method"] == "thread/inject_items" {
				params, _ := m["params"].(map[string]any)
				items, _ := params["items"].([]any)
				for _, item := range items {
					obj, _ := item.(map[string]any)
					content, _ := obj["content"].([]any)
					for _, part := range content {
						block, _ := part.(map[string]any)
						text, _ := block["text"].(string)
						f.metadata += "\n" + text
						f.inputContext = text
					}
				}
				f.emit(map[string]any{"id": m["id"], "result": map[string]any{}})
				continue
			}
			return m, true
		}
	}
	return nil, false
}

func (f *fake) has(word string) bool { return strings.Contains(f.prompt, word) }

func (f *fake) failPre() {
	if f.has("HANGTERM") {
		f.waitForTerm(30 * time.Second)
		os.Exit(0)
	}
	if f.has("HANGPRE=" + f.name) {
		_ = os.WriteFile(filepath.Join(f.state, "hang-pre"), nil, 0o600)
		time.Sleep(30 * time.Second)
		os.Exit(3)
	}
	if f.has("BADLINE=" + f.name) {
		lingering := filepath.Join(f.state, "lingering")
		_ = os.WriteFile(lingering, nil, 0o600)
		fmt.Println("not a protocol line")
		time.Sleep(time.Second)
		_ = os.Remove(lingering)
		os.Exit(3)
	}
	if _, err := os.Stat(filepath.Join(f.state, "down")); err == nil && f.has("DOWN") {
		fmt.Fprintln(os.Stderr, "fake: not found")
		os.Exit(127)
	}
	if f.has("FAILPRE=" + f.name) {
		fmt.Fprintln(os.Stderr, "fake: not logged in")
		os.Exit(3)
	}
}

func (f *fake) failPost() {
	f.writeOut()
	if f.has("FAILPOST=" + f.name) {
		fmt.Fprintln(os.Stderr, "fake: crashed mid-turn")
		os.Exit(4)
	}
}

// linger keeps the process alive after its answer for LINGER=SECONDS.
func (f *fake) linger() {
	_, rest, ok := strings.Cut(f.prompt, "LINGER=")
	if !ok {
		return
	}
	n, _ := strconv.Atoi(strings.Fields(rest + " ")[0])
	f.waitForTerm(time.Duration(n) * time.Second)
	_ = os.Remove(filepath.Join(f.state, "lingering"))
}

func (f *fake) waitForTerm(d time.Duration) {
	term := make(chan os.Signal, 1)
	if f.has("NOTERM") {
		signal.Ignore(syscall.SIGTERM)
	} else {
		signal.Notify(term, syscall.SIGTERM)
	}
	_ = os.WriteFile(filepath.Join(f.state, "signal-ready"), nil, 0o600)
	select {
	case <-time.After(d):
	case <-term:
		_ = os.WriteFile(filepath.Join(f.state, "terminated"), nil, 0o600)
	}
}

// Exercise the actual command hook configured by prepareContext, including
// native JSON input and additionalContext output, instead of reading a file.
func invokeContextHook(prompt string) (string, bool) {
	for i, arg := range os.Args {
		if arg != "--settings" || i+1 >= len(os.Args) {
			continue
		}
		var settings struct {
			Hooks map[string][]struct {
				Hooks []struct {
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if json.Unmarshal([]byte(os.Args[i+1]), &settings) != nil {
			continue
		}
		for _, group := range settings.Hooks["UserPromptSubmit"] {
			for _, hook := range group.Hooks {
				if !strings.Contains(hook.Command, " hook input-context") {
					continue
				}
				data, _ := json.Marshal(map[string]string{"prompt": prompt})
				cmd := exec.Command("/bin/sh", "-c", hook.Command)
				cmd.Stdin = bytes.NewReader(data)
				output, err := cmd.CombinedOutput()
				if err != nil {
					return fmt.Sprintf("synthetic hook failure: %v %s", err, output), false
				}
				var result struct {
					Output struct {
						Event   string `json:"hookEventName"`
						Context string `json:"additionalContext"`
					} `json:"hookSpecificOutput"`
				}
				if json.Unmarshal(output, &result) != nil {
					return "synthetic hook invalid JSON: " + string(output), false
				}
				return result.Output.Context, result.Output.Event == "UserPromptSubmit"
			}
		}
	}
	return "", false
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// control calls the scheduler tool through a child MCP server process.
func (f *fake) control(enc string) {
	args, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return
	}
	self, err := os.Executable()
	if err != nil {
		return
	}
	call, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "heimdall_scheduler", "arguments": json.RawMessage(args)}})
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"fake","version":"1"}}}` + "\n" + string(call) + "\n"
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), "FAKE_CONTROL_MCP="+os.Getenv("FAKE_CONTROL_SOCKET"))
	cmd.Stdin = strings.NewReader(input)
	out, _ := cmd.Output()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var resp struct {
		Result struct {
			Content []struct{ Text string } `json:"content"`
			IsError bool                    `json:"isError"`
		} `json:"result"`
	}
	text := "no tool result"
	if json.Unmarshal([]byte(lines[len(lines)-1]), &resp) == nil && len(resp.Result.Content) == 1 {
		text = resp.Result.Content[0].Text
	}
	rec, _ := json.Marshal(map[string]any{"args": json.RawMessage(args), "text": text, "is_error": resp.Result.IsError})
	file, err := os.OpenFile(filepath.Join(f.state, "control.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		fmt.Fprintln(file, string(rec))
		file.Close()
	}
}

// t3Send emits one native T3 send tool call (T3SEND=BASE64) in the Claude
// stream, as Claude reports an MCP tool's use and result.
func (f *fake) t3Send(session string) {
	for _, w := range strings.Fields(f.prompt) {
		enc, ok := strings.CutPrefix(w, "T3SEND=")
		if !ok {
			continue
		}
		// Each call its own id, as Claude gives them; the same token (a
		// prompt that repeats it) is the same call reported again.
		sum := sha256.Sum256([]byte(enc))
		id := "toolu_t3_" + hex.EncodeToString(sum[:6])
		b, err := base64.StdEncoding.DecodeString(enc)
		var call struct {
			Tool   string          `json:"tool"`
			Args   json.RawMessage `json:"args"`
			Result json.RawMessage `json:"result"`
			Error  bool            `json:"error"`
		}
		if err != nil || json.Unmarshal(b, &call) != nil {
			continue
		}
		if call.Tool == "" {
			call.Tool = "mcp__t3__t3_thread_send"
		}
		var args map[string]any
		if json.Unmarshal(call.Args, &args) == nil && args["message"] == "{MESSAGE}" {
			if _, rest, ok := strings.Cut(f.prompt, "BEGIN MESSAGE\n"); ok {
				body, _, _ := strings.Cut(rest, "\nEND MESSAGE")
				args["message"] = body
				call.Args, _ = json.Marshal(args)
			}
		}
		f.emit(map[string]any{"type": "assistant", "session_id": session, "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": call.Tool, "input": call.Args}}}})
		f.emit(map[string]any{"type": "user", "session_id": session, "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": call.Error, "content": call.Result}}}})
	}
}

func (f *fake) answer() string {
	for _, w := range strings.Fields(f.prompt) {
		if enc, ok := strings.CutPrefix(w, "CONTROL="); ok {
			f.control(enc)
		}
	}
	for _, w := range strings.Fields(f.prompt) {
		if enc, ok := strings.CutPrefix(w, "SAY="); ok {
			if b, err := base64.StdEncoding.DecodeString(enc); err == nil {
				// {OUTBOX} names the outbox the prompt gave, as a model might.
				if m := outbox.FindStringSubmatch(f.metadata + "\n" + f.prompt); m != nil {
					return strings.ReplaceAll(string(b), "{OUTBOX}", m[1])
				}
				return string(b)
			}
		}
	}
	lines := strings.Split(strings.TrimSpace(f.metadata+"\n"+f.prompt), "\n")
	var ext []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PI_EXTERNAL_") || strings.HasPrefix(kv, "A2A_CALLER_") || strings.HasPrefix(kv, "PI_RESTRICTED_") || strings.HasPrefix(kv, "PI_TRANSPORT_CHILD=") || strings.HasPrefix(kv, "PI_SCHEDULER_TOOLS=") {
			ext = append(ext, kv)
		}
	}
	sort.Strings(ext)
	frame := ""
	for _, l := range lines {
		if strings.HasPrefix(l, "[Heimdall |") {
			frame = l
			break
		}
	}
	answer := fmt.Sprintf("%s#%d resumed=%v steers=%d mem=%s head=%q frame=%q last=%q ext=%q home=%q", f.name, f.turn, f.resumed, len(f.steers), os.Getenv("MEMENTO_PROCESSING"), lines[0], frame, lines[len(lines)-1], strings.Join(ext, " "), os.Getenv("HOME"))
	return f.react(answer)
}

var outbox = regexp.MustCompile(`\[Files out: ([^\]\s]+)\]`)

// writeOut saves WRITE=<name>:<content> files (no spaces) and
// WRITE64=<name>:<base64> files into the outbox
// the prompt names, as a harness's own tools would.
func (f *fake) writeOut() {
	m := outbox.FindStringSubmatch(f.metadata + "\n" + f.prompt)
	if m == nil {
		return
	}
	for _, w := range strings.Fields(f.prompt) {
		if spec, ok := strings.CutPrefix(w, "WRITE="); ok {
			name, body, _ := strings.Cut(spec, ":")
			_ = os.WriteFile(filepath.Join(m[1], name), []byte(body), 0o600)
		}
		if spec, ok := strings.CutPrefix(w, "WRITE@"+f.name+"="); ok {
			name, body, _ := strings.Cut(spec, ":")
			_ = os.WriteFile(filepath.Join(m[1], name), []byte(body), 0o600)
		}
		if spec, ok := strings.CutPrefix(w, "WRITE64="); ok {
			name, enc, _ := strings.Cut(spec, ":")
			if body, err := base64.StdEncoding.DecodeString(enc); err == nil {
				_ = os.WriteFile(filepath.Join(m[1], name), body, 0o600)
			}
		}
	}
}

var reactRef = regexp.MustCompile(`\[react ref: ([a-f0-9-]{36})\]`)

// react ends the answer with a reaction directive for each message ref the
// harness was given (REACT=<emoji>), or answers with the directives only
// (REACTONLY).
func (f *fake) react(answer string) string {
	all := f.metadata + "\n" + f.prompt + "\n" + strings.Join(f.steers, "\n")
	_, rest, ok := strings.Cut(all, "REACT=")
	if !ok {
		return answer
	}
	emoji, _, _ := strings.Cut(rest, " ")
	emoji, _, _ = strings.Cut(emoji, "\n")
	var lines []string
	seen := map[string]bool{}
	for _, m := range reactRef.FindAllStringSubmatch(all, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			lines = append(lines, "[react: "+m[1]+" "+emoji+"]")
		}
	}
	if strings.Contains(all, "REACTONLY") {
		return strings.Join(lines, "\n")
	}
	return answer + "\n\n" + strings.Join(lines, "\n")
}

// session advances the turn counter stored at path; create says whether
// the session must be new (true), must exist (false).
func (f *fake) session(path string, mustExist bool) error {
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		f.turn, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		f.resumed = true
	case mustExist:
		return fmt.Errorf("no such session")
	}
	f.turn++
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strconv.Itoa(f.turn)), 0o600)
}

func (f *fake) busy(steer func() bool) {
	if f.has("SLEEP") {
		time.Sleep(30 * time.Second)
	}
	if f.has("WAIT_STEER") && !f.has("FINISH") {
		for steer() {
			if len(f.steers) > 0 && strings.Contains(f.steers[len(f.steers)-1], "FINISH") {
				if f.has("STEERFAIL=" + f.name) {
					fmt.Fprintln(os.Stderr, "fake: crashed after a steer")
					os.Exit(4)
				}
				return
			}
		}
	}
}

func arg(name string) string {
	for i, a := range os.Args {
		if a == name && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return ""
}

func hasArg(name string) bool {
	for _, a := range os.Args {
		if a == name {
			return true
		}
	}
	return false
}

func (f *fake) piRPC() {
	for {
		f.steers = nil

		omp := f.name == "omp"
		m, ok := f.read()
		if !ok {
			return
		}
		if m["type"] != "prompt" {
			os.Exit(5)
		}
		f.prompt, _ = m["message"].(string)
		f.record("prompt", f.prompt, piImages(m))
		id, _ := m["id"].(string)
		f.failPre()
		dir := arg("--session-dir")
		if dir == "" || (!hasArg("--continue") && arg("--resume") == "") {
			fmt.Fprintln(os.Stderr, "fake: expected --session-dir DIR with --continue or --resume")
			os.Exit(6)
		}
		if err := f.session(filepath.Join(dir, "fake-session"), false); err != nil {
			os.Exit(7)
		}
		f.emit(map[string]any{"type": "ready"})
		f.emit(map[string]any{"type": "extension_ui_request", "id": "x1", "method": "setStatus"})
		if f.has("HANDLED") {
			// An extension command ran its handler: Pi answers the prompt
			// as handled and starts no agent run.
			f.emit(map[string]any{"type": "response", "id": id, "command": "prompt", "success": true, "data": map[string]any{"disposition": "handled"}})
			continue
		}
		f.emit(map[string]any{"type": "response", "id": id, "command": "prompt", "success": true})
		f.emit(map[string]any{"type": "agent_start"})
		if omp && f.has("TERMRESULT") {
			f.emit(map[string]any{"type": "tool_execution_start", "toolName": "bash", "toolCallId": "call1"})
			f.waitForTerm(30 * time.Second)
			f.emit(map[string]any{"type": "prompt_result", "id": id, "status": "aborted", "sessionSettled": true})
			_ = os.WriteFile(filepath.Join(f.state, "term-result"), nil, 0o600)
			return
		}
		if f.has("PROGRESS") {
			for _, event := range []map[string]any{{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "thinking_start", "contentIndex": 0}}, {"type": "message_update", "assistantMessageEvent": map[string]any{"type": "thinking_delta", "contentIndex": 0, "delta": "Checking public sources"}}, {"type": "tool_execution_start", "toolName": "web_search"}} {
				f.emit(event)
			}
		}
		if f.has("AUTHERR=" + f.name) {
			f.emit(map[string]any{"type": "message_start", "messageId": "a1", "message": map[string]any{"role": "assistant", "content": []any{}}})
			f.emit(map[string]any{"type": "message_end", "messageId": "a1", "message": map[string]any{"role": "assistant", "stopReason": "error", "errorMessage": "Your authentication token has expired. Please try signing in again.", "content": []any{}}})
			f.emit(map[string]any{"type": "agent_end"})
			return
		}
		if f.has("STREAMERR=" + f.name) {
			// The provider stream drops as OMP reports it, optionally after a tool.
			if f.has("TOOLFIRST") {
				f.emit(map[string]any{"type": "tool_execution_start", "toolName": "bash", "toolCallId": "call1"})
				f.emit(map[string]any{"type": "tool_execution_end", "toolName": "bash", "toolCallId": "call1", "isError": false, "result": map[string]any{"content": []any{}}})
			}
			f.emit(map[string]any{"type": "message_start", "messageId": "a1", "message": map[string]any{"role": "assistant", "content": []any{}}})
			f.emit(map[string]any{"type": "message_end", "messageId": "a1", "message": map[string]any{"role": "assistant", "stopReason": "error", "errorMessage": "The socket connection was closed unexpectedly", "content": []any{}}})
			f.emit(map[string]any{"type": "agent_end"})
			return
		}
		f.failPost()
		if f.has("SIGNIN_NEEDED") {
			f.emit(map[string]any{"type": "tool_execution_start", "toolName": "google_gmail_search"})
			f.emit(map[string]any{"type": "tool_execution_end", "toolName": "google_gmail_search", "isError": false,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "Send `google login` in a DM."}}, "details": map[string]any{"status": "auth_needed"}}})
		}
		if f.has("MCP_UI") {
			f.emit(map[string]any{"type": "extension_ui_request", "method": "notify", "message": "Sign in to MCP server slack in your browser: https://example.invalid/?state=x"})
		}
		if f.has("ASK_HUMAN") {
			f.emit(map[string]any{"type": "extension_ui_request", "id": "x2", "method": "select"})
			f.read()
			return
		}
		f.busy(func() bool {
			s, ok := f.read()
			if !ok {
				return false
			}
			text, _ := s["message"].(string)
			f.record("steer", text, piImages(s))
			if f.has("SLOWACK") {
				time.Sleep(time.Second)
			}
			if strings.Contains(text, "NOACK") {
				_ = os.WriteFile(filepath.Join(f.state, "steer-held"), nil, 0o600)
				time.Sleep(30 * time.Second)
				return false
			}
			if f.has("STEERREPLY") {
				prev := f.prompt
				if len(f.steers) > 0 {
					prev = f.steers[len(f.steers)-1]
				}
				n := strconv.Itoa(len(f.steers) + 1)
				f.emit(map[string]any{"type": "message_start", "messageId": "r" + n, "message": map[string]any{"role": "assistant", "content": []any{}}})
				f.emit(map[string]any{"type": "message_end", "messageId": "r" + n, "message": map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": "reply " + n + ": " + lastLine(prev)}}}})
			}
			f.emit(map[string]any{"type": "response", "id": s["id"], "command": "steer", "success": true, "data": map[string]any{"disposition": "queued"}})
			msg := map[string]any{"role": "user", "content": text}
			if omp {
				msg["steering"], msg["attribution"] = true, "user"
			}
			f.emit(map[string]any{"type": "message_start", "messageId": "u" + strconv.Itoa(len(f.steers)), "message": msg})
			f.steers = append(f.steers, text)
			return true
		})
		f.emit(map[string]any{"type": "message_start", "messageId": "a1", "message": map[string]any{"role": "assistant", "content": []any{}}})
		f.emit(map[string]any{"type": "message_end", "messageId": "a1", "message": map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": f.answer()}}}})
		if f.has("ADVISOR") {
			// OMP's advisor reviews the final answer; the model answers again.
			f.emit(map[string]any{"type": "message_start", "messageId": "a2", "message": map[string]any{"role": "assistant", "content": []any{}}})
			f.emit(map[string]any{"type": "message_end", "messageId": "a2", "message": map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": "advisor follow-up"}}}})
		}
		f.emit(map[string]any{"type": "agent_end"})
		if omp && f.has("UNSETTLED") {
			f.emit(map[string]any{"type": "prompt_result", "id": id, "status": "completed", "sessionSettled": false})
			// A steer queued at completion is answered before the session settles.
			f.emit(map[string]any{"type": "message_start", "messageId": "u-late", "message": map[string]any{"role": "user", "content": "late steer", "steering": true, "attribution": "user"}})
			f.emit(map[string]any{"type": "message_start", "messageId": "a-late", "message": map[string]any{"role": "assistant", "content": []any{}}})
			f.emit(map[string]any{"type": "message_end", "messageId": "a-late", "message": map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": "late reply"}}}})
			f.emit(map[string]any{"type": "agent_end"})
			f.emit(map[string]any{"type": "session_settled"})
		} else if omp && f.has("SETTLE_LATER") {
			f.emit(map[string]any{"type": "prompt_result", "id": id, "status": "completed", "sessionSettled": false})
			f.emit(map[string]any{"type": "session_settled"})
		} else if omp {
			f.emit(map[string]any{"type": "prompt_result", "id": id, "status": "completed", "sessionSettled": true})
		} else {
			f.emit(map[string]any{"type": "agent_settled"})
		}
		if f.has("LINGER=") {
			return
		}
	}
}

func (f *fake) claude() {
	for {
		f.steers = nil

		sid, resume := arg("--session-id"), arg("--resume")
		m, ok := f.read()
		if !ok {
			return
		}
		if m["type"] != "user" {
			os.Exit(5)
		}
		msg, _ := m["message"].(map[string]any)
		var images int
		f.prompt, images = claudeContent(msg["content"])
		f.record("prompt", f.prompt, images)
		f.failPre()
		id := sid
		if resume != "" {
			id = resume
		}
		fresh := f.turn == 0
		if id == "" || f.session(filepath.Join(f.state, "claude-"+id), resume != "") != nil || fresh && sid != "" && f.resumed && f.turn == 1 {
			fmt.Fprintln(os.Stderr, "fake: session unusable")
			os.Exit(6)
		}
		// Claude replays the user message's content as it was sent.
		replay := func(uuid string, content any) {
			f.emit(map[string]any{"type": "user", "session_id": id, "uuid": uuid, "isReplay": true, "parent_tool_use_id": nil, "message": map[string]any{"role": "user", "content": content}})
		}
		result := func(text string) {
			e := map[string]any{"type": "result", "subtype": "success", "session_id": id, "is_error": false, "result": text}
			if f.has("DENIAL_RESULT") {
				e["permission_denials"] = []any{map[string]any{"tool_name": "Bash", "tool_input": map[string]string{"command": "PRIVATE_COMMAND"}}}
			}
			f.emit(e)
		}
		f.emit(map[string]any{"type": "system", "subtype": "init", "session_id": id})
		switch {
		case f.has("EARLYRESULT"):
			result(f.answer())
			return
		case f.has("EARLYASK"):
			f.emit(map[string]any{"type": "control_request", "session_id": id})
			f.read()
			return
		}
		replay("u0", msg["content"])
		f.failPost()
		f.t3Send(id)
		if f.has("DENIAL_SYSTEM") {
			f.emit(map[string]any{"type": "system", "subtype": "permission_denied", "session_id": id, "tool_name": "Bash", "tool_input": map[string]string{"command": "PRIVATE_COMMAND"}})
		}
		if f.has("DENIAL_EMPTY") {
			result("")
			continue
		}
		if f.has("STEERLATE") {
			s, ok := f.read()
			if !ok {
				result(f.answer())
				return
			}
			sm, _ := s["message"].(map[string]any)
			text, images := claudeContent(sm["content"])
			priorContext := f.metadata
			f.record("steer", text, images)
			nextContext := f.metadata
			f.metadata = priorContext
			result(f.answer())
			f.metadata = nextContext
			replay("u1", sm["content"])
			f.steers = append(f.steers, text)
			switch {
			case f.has("LATEHANG"):
				time.Sleep(30 * time.Second)
				return
			case f.has("LATECRASH"):
				fmt.Fprintln(os.Stderr, "fake: crashed in the late turn")
				os.Exit(4)
			case f.has("LATEFAIL"):
				f.emit(map[string]any{"type": "result", "subtype": "error_during_execution", "session_id": id, "is_error": true, "result": "fake late failure"})
			case f.has("LATEASK"):
				f.emit(map[string]any{"type": "control_request", "session_id": id})
			case f.has("LATEEXIT"):
				return
			default:
				result("late reply: " + lastLine(text))
			}
			for ok {
				_, ok = f.read()
			}
			return
		}
		if f.has("ASK_HUMAN") {
			f.emit(map[string]any{"type": "control_request", "session_id": id})
			f.read()
			return
		}
		f.busy(func() bool {
			s, ok := f.read()
			if !ok {
				return false
			}
			sm, _ := s["message"].(map[string]any)
			text, images := claudeContent(sm["content"])
			f.record("steer", text, images)
			replay("u"+strconv.Itoa(len(f.steers)+1), sm["content"])
			f.steers = append(f.steers, text)
			return true
		})
		if f.has("BADRESULT") {
			f.emit(map[string]any{"type": "assistant", "session_id": id, "message": map[string]any{"id": "final", "role": "assistant", "content": []map[string]string{{"type": "text", "text": "must not publish"}}}})
			f.emit(map[string]any{"type": "result", "session_id": id, "result": 42})
			// Keep stream mode alive until Heimdall closes input on failure.
			for {
				if _, ok := f.read(); !ok {
					return
				}
			}
		}
		if f.has("BLANKLINE") || f.has("WRONGTYPE") {
			f.emit(map[string]any{"type": "assistant", "session_id": id, "message": map[string]any{"id": "final", "role": "assistant", "content": []map[string]string{{"type": "text", "text": "complete answer"}}}})
			if f.has("BLANKLINE") {
				fmt.Fprintln(os.Stdout)
			}
			if f.has("WRONGTYPE") {
				f.emit(map[string]any{"type": "system", "message": "optional status"})
			}
			if f.has("NORESULT") {
				return
			}
		}
		result(f.answer())
		if f.has("LINGER=") {
			return
		}
	}
}

func (f *fake) codex() {
	reply := func(id any, result any) { f.emit(map[string]any{"id": id, "result": result}) }
	m, ok := f.read()
	if !ok || m["method"] != "initialize" {
		os.Exit(5)
	}
	reply(m["id"], map[string]any{})
	if m, ok = f.read(); !ok || m["method"] != "initialized" {
		os.Exit(5)
	}
	start, ok := f.read()
	if !ok {
		os.Exit(5)
	}
	params, _ := start["params"].(map[string]any)
	thread := ""
	switch start["method"] {
	case "thread/start":
		if params["ephemeral"] != false {
			os.Exit(6)
		}
		thread = "thread-" + randHex()
		_ = f.session(filepath.Join(f.state, "codex-"+thread), false)
	case "thread/resume":
		thread, _ = params["threadId"].(string)
		if f.session(filepath.Join(f.state, "codex-"+thread), true) != nil {
			f.emit(map[string]any{"id": start["id"], "error": map[string]any{"code": -32600, "message": "no such thread"}})
			f.read()
			return
		}
	default:
		os.Exit(5)
	}
	reply(start["id"], map[string]any{"thread": map[string]any{"id": thread}})
	seenTurn := false
	for {
		f.steers = nil
		turnReq, ok := f.read()
		if !ok {
			return
		}
		if turnReq["method"] != "turn/start" {
			os.Exit(5)
		}
		if seenTurn {
			_ = f.session(filepath.Join(f.state, "codex-"+thread), true)
		}
		seenTurn = true
		turnID := fmt.Sprintf("turn-%d", f.turn)
		tp, _ := turnReq["params"].(map[string]any)
		var images int
		f.prompt, images = codexInput(tp["input"])
		f.record("prompt", f.prompt, images)
		f.failPre()
		reply(turnReq["id"], map[string]any{"turn": map[string]any{"id": turnID}})
		f.emit(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": thread, "turn": map[string]any{"id": turnID}}})
		f.failPost()
		if f.has("MCP_SCAN_") {
			item := map[string]any{"id": "mcp-read", "type": "mcpToolCall", "server": "codex_apps", "tool": "slack_slack_read_thread", "status": "inProgress", "arguments": map[string]any{}}
			f.emit(map[string]any{"method": "item/started", "params": map[string]any{"threadId": thread, "turnId": turnID, "item": item}})
			if !f.has("MCP_SCAN_START_ONLY") {
				item["status"] = "completed"
				item["result"] = map[string]any{"content": []any{}}
				if f.has("MCP_SCAN_ERROR") {
					item["status"] = "failed"
					item["error"] = map[string]any{"message": "synthetic failure"}
				}
				if f.has("MCP_SCAN_ISERROR") {
					item["result"] = map[string]any{"content": []any{}, "isError": true}
				}
				f.emit(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": thread, "turnId": turnID, "item": item}})
			}
		}
		if f.has("FINALFIRST") {
			f.emit(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": thread, "turnId": turnID, "item": map[string]any{"id": "i0", "type": "agentMessage", "text": "early answer: " + lastLine(f.prompt), "phase": "final_answer"}}})
		}
		if f.has("ASK_HUMAN") {
			f.emit(map[string]any{"id": 99, "method": "item/commandExecution/requestApproval", "params": map[string]any{"threadId": thread, "turnId": turnID, "reason": "fake wants to run a command"}})
			f.read()
			return
		}
		f.busy(func() bool {
			s, ok := f.read()
			if !ok {
				return false
			}
			sp, _ := s["params"].(map[string]any)
			text, images := codexInput(sp["input"])
			f.record("steer", text, images)
			reply(s["id"], map[string]any{"turnId": turnID})
			f.steers = append(f.steers, text)
			return true
		})
		f.emit(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": thread, "turnId": turnID, "item": map[string]any{"id": "i1", "type": "agentMessage", "text": f.answer(), "phase": "final_answer"}}})
		f.emit(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": thread, "turn": map[string]any{"id": turnID, "status": "completed"}}})
		if f.has("LINGER=") {
			return
		}
	}
}

// agy speaks Antigravity's ACP server (`agy acp`) as checked on 1.5.27:
// initialize, session/new (its _meta.antigravity.systemPrompt.append kept
// with the conversation; a resume's own append replaces it), session/resume or session/load (FAKE_AGY_LOAD=1:
// load only, replaying an update first), then session/prompt, many per
// process. A prompt that arrives while WAIT_STEER runs is a steer: the
// earlier prompt is answered with a bare end_turn (the handover), unless
// FINALFIRST answers it first with usage; session/cancel ends the running
// prompt as cancelled (recorded in STATE/agy-cancel). ASK_HUMAN asks
// session/request_permission and records the reply in STATE/agy-permission;
// ASK_INPUT sends another client request. REFUSESTEER refuses the next
// prompt (a steer) with an error, then answers. TOOL reports one tool call after
// commentary text; TOOLONLY ends after the tool with no text after it;
// TOOLEXIT exits after the tool completed, before any reply. BARESTOP=WHY
// (with WAIT_STEER) ends the earlier prompt with a bare WHY stop reason
// when a steer arrives. STALEREJECT sends session-level updates, then
// refuses the prompt with an error. A prompt is taken with a thought
// chunk (usage_update alone is session-level). FAKE_AGY_AUTH=1 refuses
// session/new as unauthenticated; FAKE_AGY_RESUME_RESULT=RAW answers
// session/resume and session/load with that raw JSON result. A file
// STATE/agy-hang-init makes the next process hang in initialize (removed).
// FAKE_AGY_NEW_RESULT=RAW answers session/new with that raw JSON result.
func (f *fake) agy() {
	if file, err := os.OpenFile(filepath.Join(f.state, "pids"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); err == nil {
		fmt.Fprintln(file, os.Getpid())
		file.Close()
	}
	conv, path := "", ""
	update := func(u map[string]any) {
		f.emit(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": conv, "update": u}})
	}
	chunk := func(text string) {
		update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}})
	}
	result := func(id any, v any) { f.emit(map[string]any{"jsonrpc": "2.0", "id": id, "result": v}) }
	usage := map[string]any{"inputTokens": 100, "outputTokens": 10, "cachedReadTokens": 50, "cachedWriteTokens": 0, "totalTokens": 160}
	open := func(m map[string]any) map[string]any { p, _ := m["params"].(map[string]any); return p }
	for {
		m, ok := f.read()
		if !ok {
			return
		}
		id, method, params := m["id"], m["method"], open(m)
		switch method {
		case "initialize":
			if os.Remove(filepath.Join(f.state, "agy-hang-init")) == nil {
				// Once: this process never answers its protocol start.
				time.Sleep(30 * time.Second)
				return
			}
			caps := map[string]any{"loadSession": true, "promptCapabilities": map[string]any{"image": true},
				"sessionCapabilities": map[string]any{"resume": map[string]any{}},
				"_meta":               map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]any{"append": true}}}}
			if os.Getenv("FAKE_AGY_LOAD") == "1" {
				caps["sessionCapabilities"] = map[string]any{}
			}
			result(id, map[string]any{"protocolVersion": 1, "agentCapabilities": caps})
		case "session/new":
			if os.Getenv("FAKE_AGY_AUTH") == "1" {
				f.emit(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32000, "message": "Authentication required"}})
				continue
			}
			conv = uuid()
			path = filepath.Join(f.state, "agy-"+conv)
			meta, _ := params["_meta"].(map[string]any)
			ag, _ := meta["antigravity"].(map[string]any)
			sp, _ := ag["systemPrompt"].(map[string]any)
			f.instructions, _ = sp["append"].(string)
			_ = os.WriteFile(path+".rules", []byte(f.instructions), 0o600)
			_ = os.WriteFile(path, []byte("0"), 0o600)
			// The session's mcpServers as sent (STATE/agy-mcp-servers).
			if servers, err := json.Marshal(params["mcpServers"]); err == nil {
				_ = os.WriteFile(filepath.Join(f.state, "agy-mcp-servers"), servers, 0o600)
			}
			f.turn, f.resumed = 0, false
			if raw := os.Getenv("FAKE_AGY_NEW_RESULT"); raw != "" {
				result(id, json.RawMessage(raw))
				continue
			}
			result(id, map[string]any{"sessionId": conv})
		case "session/resume", "session/load":
			conv, _ = params["sessionId"].(string)
			path = filepath.Join(f.state, "agy-"+conv)
			raw, err := os.ReadFile(path)
			if err != nil {
				f.emit(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32002, "message": "conversation not found"}})
				continue
			}
			rules, _ := os.ReadFile(path + ".rules")
			f.instructions = string(rules)
			if meta, ok := params["_meta"].(map[string]any); ok {
				// A resume's append replaces the conversation's rules.
				ag, _ := meta["antigravity"].(map[string]any)
				sp, _ := ag["systemPrompt"].(map[string]any)
				f.instructions, _ = sp["append"].(string)
				_ = os.WriteFile(path+".rules", []byte(f.instructions), 0o600)
			}
			f.turn, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			f.resumed = true
			if method == "session/load" {
				chunk("REPLAYED old answer")
			}
			if raw := os.Getenv("FAKE_AGY_RESUME_RESULT"); raw != "" {
				result(id, json.RawMessage(raw))
				continue
			}
			result(id, map[string]any{"sessionId": conv})
		case "session/prompt":
			if !f.agyTurn(id, params, conv, path, update, chunk, result, usage) {
				return
			}
		}
	}
}

// agyTurn runs one session/prompt; false ends the fake.
func (f *fake) agyTurn(id any, params map[string]any, conv, path string, update func(map[string]any), chunk func(string), result func(any, any), usage map[string]any) bool {
	f.steers = nil
	f.prompt, _ = acpContent(params["prompt"])
	_, images := acpContent(params["prompt"])
	f.record("prompt", f.prompt, images)
	if f.has("STALEREJECT") {
		update(map[string]any{"sessionUpdate": "usage_update", "used": 1, "size": 1000})
		update(map[string]any{"sessionUpdate": "session_info_update", "title": "old"})
		f.emit(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32603, "message": "prompt rejected"}})
		return true
	}
	f.failPre()
	f.turn++
	_ = os.WriteFile(path, []byte(strconv.Itoa(f.turn)), 0o600)
	update(map[string]any{"sessionUpdate": "usage_update", "used": 1, "size": 1000})
	update(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "thinking"}})
	f.failPost()
	if f.has("SLOW") {
		time.Sleep(2 * time.Second)
	}
	if f.has("ASK_HUMAN") || f.has("ASK_INPUT") {
		req := map[string]any{"jsonrpc": "2.0", "id": "ask-1", "method": "session/request_permission", "params": map[string]any{"sessionId": conv,
			"toolCall": map[string]any{"name": "run_command", "kind": "execute", "status": "pending"},
			"options":  []any{map[string]any{"optionId": "allow", "kind": "allow_once"}, map[string]any{"optionId": "deny", "kind": "reject_once"}}}}
		if f.has("ASK_INPUT") {
			req["method"] = "session/elicit"
		}
		f.emit(req)
		reply, ok := f.read()
		if ok {
			raw, _ := json.Marshal(reply)
			_ = os.WriteFile(filepath.Join(f.state, "agy-permission"), raw, 0o600)
		}
		chunk("done after the reply")
		result(id, map[string]any{"stopReason": "end_turn", "usage": usage})
		return ok
	}
	if f.has("TOOL") {
		chunk("Let me check. ")
		update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c1", "name": "run_command", "kind": "execute", "status": "in_progress", "title": "echo private-args"})
		update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "c1", "name": "run_command", "kind": "execute", "status": "completed", "title": "echo private-args"})
		if f.has("TOOLEXIT") {
			fmt.Fprintln(os.Stderr, "fake: exited after a tool")
			os.Exit(4)
		}
		if f.has("TOOLONLY") {
			result(id, map[string]any{"stopReason": "end_turn", "usage": usage})
			return true
		}
	}
	current := id
	if f.has("REFUSESTEER") {
		// Busy: the next prompt is refused, as agy refuses one it cannot
		// take now; this prompt then answers.
		if m, ok := f.read(); ok && m["method"] == "session/prompt" {
			f.emit(map[string]any{"jsonrpc": "2.0", "id": m["id"], "error": map[string]any{"code": -32000, "message": "busy"}})
		}
	}
	if f.has("SLEEP") {
		time.Sleep(30 * time.Second)
	}
	if f.has("WAIT_STEER") && !f.has("FINISH") {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			m, ok := f.read()
			if !ok {
				return false
			}
			switch m["method"] {
			case "session/cancel":
				_ = os.WriteFile(filepath.Join(f.state, "agy-cancel"), nil, 0o600)
				result(current, map[string]any{"stopReason": "cancelled"})
				return true
			case "session/prompt":
				text, n := acpContent(m["params"].(map[string]any)["prompt"])
				f.record("steer", text, n)
				if f.has("FINALFIRST") {
					// Answered before reading the steer: its own result with
					// usage; the steer waits as the next prompt until cancelled.
					chunk("early answer: " + lastLine(f.prompt))
					result(current, map[string]any{"stopReason": "end_turn", "usage": usage})
					for {
						c, ok := f.read()
						if !ok {
							return false
						}
						if c["method"] == "session/cancel" {
							_ = os.WriteFile(filepath.Join(f.state, "agy-cancel"), nil, 0o600)
							result(m["id"], map[string]any{"stopReason": "cancelled"})
							return true
						}
					}
				}
				if _, why, ok := strings.Cut(f.prompt, "BARESTOP="); ok {
					// A bare stop that is no handover: the steer is not taken.
					result(current, map[string]any{"stopReason": strings.Fields(why + " ")[0]})
					for {
						if _, ok := f.read(); !ok {
							return false
						}
					}
				}
				// The handover: the earlier prompt ends bare.
				result(current, map[string]any{"stopReason": "end_turn"})
				current = m["id"]
				f.steers = append(f.steers, text)
			}
			if len(f.steers) > 0 && strings.Contains(f.steers[len(f.steers)-1], "FINISH") {
				if f.has("STEERFAIL=" + f.name) {
					fmt.Fprintln(os.Stderr, "fake: crashed after a steer")
					os.Exit(4)
				}
				break
			}
		}
	}
	chunk(f.answer())
	result(current, map[string]any{"stopReason": "end_turn", "usage": usage})
	return !f.has("LINGER=")
}

// acpContent is an ACP prompt's text and image count: text blocks, then
// {type:"image", mimeType, data:<base64>}; a malformed one ends the fake.
func acpContent(raw any) (string, int) {
	blocks, _ := raw.([]any)
	text, images := "", 0
	for _, b := range blocks {
		block, _ := b.(map[string]any)
		switch block["type"] {
		case "text":
			t, _ := block["text"].(string)
			text += t
		case "image":
			if !isImageType(block["mimeType"]) || !isBase64(block["data"]) {
				fmt.Fprintln(os.Stderr, "fake: malformed image")
				os.Exit(8)
			}
			images++
		default:
			os.Exit(8)
		}
	}
	return text, images
}

// piImages counts a Pi/OMP RPC prompt or steer's images, each
// {type:"image", data:<base64>, mimeType}; a malformed one ends the fake.
func piImages(m map[string]any) int {
	list, _ := m["images"].([]any)
	for _, raw := range list {
		im, _ := raw.(map[string]any)
		if im["type"] != "image" || !isImageType(im["mimeType"]) || !isBase64(im["data"]) {
			fmt.Fprintln(os.Stderr, "fake: malformed image")
			os.Exit(8)
		}
	}
	return len(list)
}

// claudeContent is a stream-json user message's text and image count: a
// string, or text blocks and {type:"image", source:{type:"base64", ...}}.
func claudeContent(raw any) (string, int) {
	if text, ok := raw.(string); ok {
		return text, 0
	}
	blocks, _ := raw.([]any)
	text, images := "", 0
	for _, b := range blocks {
		block, _ := b.(map[string]any)
		switch block["type"] {
		case "text":
			t, _ := block["text"].(string)
			text += t
		case "image":
			src, _ := block["source"].(map[string]any)
			if src["type"] != "base64" || !isImageType(src["media_type"]) || !isBase64(src["data"]) {
				fmt.Fprintln(os.Stderr, "fake: malformed image")
				os.Exit(8)
			}
			images++
		default:
			os.Exit(8)
		}
	}
	return text, images
}

// codexInput is an app-server turn input's text and image count: one text
// item, then {type:"localImage", path} items naming files that exist.
func codexInput(raw any) (string, int) {
	items, _ := raw.([]any)
	text, images := "", 0
	for i, it := range items {
		item, _ := it.(map[string]any)
		switch {
		case i == 0 && item["type"] == "text":
			text, _ = item["text"].(string)
		case i > 0 && item["type"] == "localImage":
			path, _ := item["path"].(string)
			if _, err := os.Stat(path); err != nil || !filepath.IsAbs(path) {
				fmt.Fprintln(os.Stderr, "fake: image path unreadable")
				os.Exit(8)
			}
			images++
		default:
			os.Exit(8)
		}
	}
	return text, images
}

func isImageType(v any) bool {
	s, _ := v.(string)
	return strings.HasPrefix(s, "image/")
}

func isBase64(v any) bool {
	s, _ := v.(string)
	_, err := base64.StdEncoding.DecodeString(s)
	return s != "" && err == nil
}

func randHex() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
