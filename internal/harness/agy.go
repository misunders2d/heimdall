package harness

// Ported from AgentNet internal/client/agyacp.go at revision
// 28fe4fc8 (Antigravity's Agent Client Protocol server, `agy acp`):
// JSON-RPC 2.0, one message per line on stdio. initialize, then
// session/new, or session/resume (session/load when only that is offered;
// its replayed updates arrive before the prompt and are not read), then
// session/prompt. A prompt sent while a turn runs joins that turn: agy
// answers the earlier session/prompt at once with a bare end_turn (no
// usage, no answer text since the correction) and ends the turn with the
// newer prompt's reply, so that handover is the native acceptance of the
// steer. Checked live on agy 1.5.27 (2026-12-09): the handover shape,
// subagent updates staying off the parent sessionId, images
// (promptCapabilities.image), _meta.antigravity.systemPrompt.append (kept
// across a cold session/resume; a resume's own append replaces it), and
// per-turn usage in the prompt result.
//
// Changes for Heimdall: the bridge serves warm workers (a retained process
// takes later turns as attached bridges with only session/prompt, and its
// stdin stays open between turns); images go natively as ACP image blocks;
// the conversation's session rules go in _meta.antigravity.systemPrompt.append
// at every cold session/new or session/resume (never the owner's policy: agy loads the owner's files
// itself; an employee's carry the shared AGENTS.md and policy, as employee
// Claude's); mcpServers is empty for owners and carries an employee's
// approved business servers in-band (never argv or a file); public tool
// progress is reported; ready (the side-effect boundary) is agy's first
// turn update after the prompt (message, thought or tool; never a
// session-level usage_update or session_info_update) or its non-error reply. A permission request is rejected once and
// any other client request is refused (-32601); either ends the turn as
// needs human. The one exception: an employee turn's call to an approved
// business MCP server is allowed once (mcpApprovalLocked). Owner launches add --dangerously-skip-permissions
// (Heimdall's choice, not AgentNet's: agy acp ignores --mode); employees
// never get it.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// agyTurns keeps each bridge's JSON-RPC ids apart on a shared process.
var agyTurns atomic.Int64

var errAgySkipped = errors.New("not written: the request already ended")

const agyStopped = "stopped before the request reached Antigravity"

type agySteer struct {
	id, text string
	result   chan SteerOutcome
	said     int  // the request's said when this steer was made
	writing  bool // its write has begun
	sent     bool // its write succeeded
	taken    bool // agy handed the turn over to it
	resolved bool
}

func (s *agySteer) resolveLocked(o SteerOutcome) {
	if !s.resolved {
		s.resolved = true
		s.result <- o
	}
}

type agyBridge struct {
	warm          bool
	progress      func(Progress)
	sessionOpened func(string) error

	writes                         sync.WaitGroup
	ctx                            context.Context
	input                          io.WriteCloser
	ready, answered, closed        chan struct{}
	cancelled                      atomic.Bool // a stop came: no session/prompt is written after it
	readyOnce, answerOnce, closeOn sync.Once
	mu, writeMu, readMu            sync.Mutex
	writeTurn                      *sync.Cond // on writeMu: messages leave in the order they were made
	madeWrites, sentWrites         uint64
	buf                            []byte

	dir, prompt, rules string
	images             []Image
	mcpServers         []any
	approvedMCP        []string // employee: the servers whose MCP calls Heimdall approves
	secrets            []string // employee: the turn's bearers, never in a failure text
	ephemeral          bool     // employee: its conversation dies with the lease; never resumed
	session            string   // expected (resume, warm) or assigned by session/new
	resume, attached   bool
	imageOK            bool // agy takes image blocks (promptCapabilities.image)
	next               int64
	initID, sessionID  int64
	startMethod        string              // session/new, session/resume or session/load
	prompts            []int64             // unanswered session/prompt ids, oldest first
	steers             map[int64]*agySteer // steers not yet taken, by prompt id
	seen               map[string]string   // steers agy took: id → text

	active, done, published, failed bool
	approved                        bool // Heimdall allowed a tool call this request
	// A stop and the prompt's write are fenced: a stop before the write
	// began (cancelled, set without the bridge lock; read under mu) means
	// the prompt is never written; once it began (promptBegun, under mu)
	// agy may hold it, and session/cancel follows it.
	promptBegun          bool // this request's session/prompt write began
	prompted             bool // this request's session/prompt was written
	run                  limitedBuffer
	answer               string
	said                 int // answer text bytes read this request
	late                 bool
	running              bool
	failure, human, stop string
}

func newAgyBridge(ctx context.Context, cmd *exec.Cmd, prompt string, images []Image, session Session, rules string) (*agyBridge, error) {
	input, err := turnInput(cmd)
	if err != nil {
		return nil, err
	}
	b := attachAgyBridge(ctx, input, cmd.Dir, prompt, images, session.ID, session.Resume, false)
	b.rules = rules
	return b, nil
}

// attachAgyBridge decodes one request over input. A warm worker attaches a
// new bridge per turn to its running process, which already serves session
// (attached): only session/prompt is sent.
func attachAgyBridge(ctx context.Context, input io.WriteCloser, dir, prompt string, images []Image, session string, resume, attached bool) *agyBridge {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs // ACP takes an absolute working directory
	}
	b := &agyBridge{warm: isWarmInput(input), ctx: ctx, input: input, dir: dir, prompt: prompt, images: images, mcpServers: []any{},
		session: session, resume: resume, attached: attached, next: agyTurns.Add(1) << 20,
		ready: make(chan struct{}), answered: make(chan struct{}), closed: make(chan struct{}),
		steers: map[int64]*agySteer{}, seen: map[string]string{}, run: limitedBuffer{max: maxAnswer + 1}}
	b.writeTurn = sync.NewCond(&b.writeMu)
	return b
}

// begin sends the first message; called once the bridge's callbacks are set.
func (b *agyBridge) begin() {
	b.mu.Lock()
	if (b.resume || b.attached) && !validAgyConversation(b.session) {
		// Never sent: agy would be asked for a conversation that is not one.
		b.failLocked(agyDamaged)
	} else if b.attached {
		b.promptLocked()
	} else {
		b.initID = b.idLocked()
		b.writeLocked(acpCall(b.initID, "initialize", map[string]any{
			"protocolVersion":    1,
			"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false},
			"clientInfo":         map[string]string{"name": "heimdall", "version": "1"},
		}), "Antigravity did not accept the protocol start")
	}
	b.mu.Unlock()
	go func() {
		select {
		case <-b.ctx.Done():
			b.close()
		case <-b.closed:
		}
	}()
}

func acpCall(id int64, method string, params any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
}

func (b *agyBridge) idLocked() int64 { b.next++; return b.next }

// writeLocked sends v in order without holding the bridge: agy may answer
// before the write returns. A failed write with a reason ends the request.
func (b *agyBridge) writeLocked(v any, why string) {
	if b.done {
		return
	}
	turn := b.madeWrites
	b.madeWrites++
	b.writes.Add(1)
	var keep func() bool
	if why != "" {
		// Handshake writes (initialize, session/new|resume|load) honor the
		// stop fence when they take their turn.
		keep = func() bool { return !b.cancelled.Load() }
	}
	go func() {
		defer b.writes.Done()
		err := b.send(turn, v, keep)
		if errors.Is(err, errAgySkipped) {
			b.fail(agyStopped)
		} else if err != nil && why != "" {
			b.fail(why)
		}
	}()
}

// send writes v in its turn; keep, when set, decides then whether it is
// still to be written. v nil closes the input in its turn instead.
func (b *agyBridge) send(turn uint64, v any, keep func() bool) error {
	return b.sendTo(turn, v, keep, nil, false)
}

// sendTo is send; after, when set, runs under writeMu before the next queued
// write is released. control (session/cancel) is written past a warm input's
// start fence: a stop cancels the request's start context before it asks
// agy to cancel the prompt already written.
func (b *agyBridge) sendTo(turn uint64, v any, keep func() bool, after func(error), control bool) (err error) {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	for b.sentWrites != turn {
		b.writeTurn.Wait()
	}
	defer func() {
		if after != nil {
			after(err)
		}
		b.sentWrites++
		b.writeTurn.Broadcast()
	}()
	if keep != nil && !keep() {
		return errAgySkipped
	}
	if v == nil {
		return b.input.Close()
	}
	if b.ctx.Err() != nil {
		return b.ctx.Err()
	}
	var out io.Writer = b.input
	if control {
		w, err := controlInput(b.input)
		if err != nil {
			return err
		}
		out = w
	}
	return json.NewEncoder(out).Encode(v)
}

// closeAfterWritesLocked closes the input after the writes already made, so
// a reply to agy (a rejected permission) leaves first. A warm worker's
// shared input is not closed for a clean answer.
func (b *agyBridge) closeAfterWritesLocked() {
	turn := b.madeWrites
	b.madeWrites++
	b.writes.Add(1)
	go func() {
		defer b.writes.Done()
		_ = b.send(turn, nil, nil)
	}()
}

func (b *agyBridge) content(text string, images []Image) []map[string]any {
	out := []map[string]any{{"type": "text", "text": text}}
	if b.imageOK {
		for _, im := range images {
			out = append(out, map[string]any{"type": "image", "mimeType": im.MIME, "data": base64.StdEncoding.EncodeToString(im.Data)})
		}
	}
	return out
}

func (b *agyBridge) promptLocked() {
	if b.cancelled.Load() {
		// A stop during the protocol start: the prompt never goes out.
		b.failLocked(agyStopped)
		return
	}
	id := b.idLocked()
	b.prompts = append(b.prompts, id)
	b.active = true
	turn := b.madeWrites
	b.madeWrites++
	b.writes.Add(1)
	call := acpCall(id, "session/prompt", map[string]any{"sessionId": b.session, "prompt": b.content(b.prompt, b.images)})
	keep := func() bool {
		// In its write turn, under mu: a stop before this point fences the
		// prompt out; after it, agy may hold the prompt and sendCancel
		// cancels it.
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.cancelled.Load() || b.done {
			return false
		}
		b.promptBegun = true
		return true
	}
	after := func(err error) {
		// Publish prompted / promptBegun before advancing sentWrites so a
		// queued session/cancel sees the completed prompt write outcome.
		b.mu.Lock()
		defer b.mu.Unlock()
		switch {
		case err == nil:
			b.prompted = true
		case errors.Is(err, errAgySkipped):
			b.failLocked(agyStopped)
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			// Refused before any byte went out (the request's context, or a
			// warm input's start fence): agy never got the prompt.
			b.promptBegun = false
			b.failLocked(agyStopped)
		default:
			b.failLocked("Antigravity did not accept the request input")
		}
	}
	go func() {
		defer b.writes.Done()
		_ = b.sendTo(turn, call, keep, after, false)
	}()
}

// readyLocked: agy took the prompt (a turn update for this conversation
// after the prompt, or the prompt's non-error reply), as Pi's agent_start.
// Before it, a failed start may fall back to another engine.
func (b *agyBridge) readyLocked() { b.readyOnce.Do(func() { close(b.ready) }) }

func (b *agyBridge) readyCh() <-chan struct{}    { return b.ready }
func (b *agyBridge) answeredCh() <-chan struct{} { return b.answered }

// steer sends input into the running turn. It is taken only when agy hands
// the turn over to it; a refused prompt stays queued as a follow-up.
func (b *agyBridge) steer(ctx context.Context, id, text string, images []Image) SteerOutcome {
	b.mu.Lock()
	if b.done || !b.active || b.ctx.Err() != nil || ctx.Err() != nil || id == "" || text == "" {
		b.mu.Unlock()
		return SteerQueued
	}
	if prior, ok := b.seen[id]; ok {
		b.mu.Unlock()
		if prior == text {
			return SteerAccepted
		}
		return SteerUnknown
	}
	for _, s := range b.steers {
		if s.id == id {
			b.mu.Unlock()
			return SteerUnknown
		}
	}
	s := &agySteer{id: id, text: text, result: make(chan SteerOutcome, 1), said: b.said}
	rpc := b.idLocked()
	b.steers[rpc] = s
	b.prompts = append(b.prompts, rpc) // before the write: the handover can come first
	turn := b.madeWrites
	b.madeWrites++
	b.writes.Add(1)
	call := acpCall(rpc, "session/prompt", map[string]any{"sessionId": b.session, "prompt": b.content(text, images)})
	b.mu.Unlock()
	go func() {
		defer b.writes.Done()
		keep := func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.steers[rpc] != s {
				return false // the request ended first: it is a follow-up
			}
			s.writing = true
			return true
		}
		err := b.send(turn, call, keep)
		b.mu.Lock()
		defer b.mu.Unlock()
		switch {
		case err == nil:
			s.sent = true
			if s.taken {
				b.acceptLocked(s) // the handover was read before the write returned
			}
		case !errors.Is(err, errAgySkipped):
			if b.steers[rpc] == s {
				delete(b.steers, rpc)
			}
			b.dropPromptLocked(rpc)
			s.resolveLocked(SteerUnknown)
			if s.taken {
				b.failLocked("Antigravity did not accept the steer input")
				return
			}
			b.settleIfOpenLocked()
		}
	}()
	select {
	case result := <-s.result:
		return result
	case <-ctx.Done():
	case <-b.ctx.Done():
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	select {
	case result := <-s.result:
		return result // given before the wait ended: it stands
	default:
	}
	if b.steers[rpc] == s && !s.writing {
		delete(b.steers, rpc) // never written: not part of the turn
		b.dropPromptLocked(rpc)
	}
	s.resolved = true
	return SteerUnknown
}

func (b *agyBridge) acceptLocked(s *agySteer) {
	b.seen[s.id] = s.text
	s.resolveLocked(SteerAccepted)
}

// settleIfOpenLocked completes a request that agy already handed over to a
// steer that then left the turn: nothing else will answer it.
func (b *agyBridge) settleIfOpenLocked() {
	if !b.done && b.stop != "" && len(b.prompts) == 0 {
		b.completeLocked(b.stop)
	}
}

func (b *agyBridge) dropPromptLocked(id int64) {
	b.prompts = slices.DeleteFunc(b.prompts, func(p int64) bool { return p == id })
}

// fence keeps a prompt not yet being written out, without the bridge lock
// (event holds it across callbacks): a stop calls it before it returns.
func (b *agyBridge) fence() { b.cancelled.Store(true) }

// sendCancel asks agy to cancel this request's running prompt (a stop).
// The write is queued. Before the prompt's write began, the prompt is never
// written and the request ends; once it began, session/cancel follows it
// in write order and goes out if the prompt's write succeeded. Only a
// prompt this bridge wrote is cancelled, never an earlier turn's or other
// native work on a shared process.
func (b *agyBridge) sendCancel() {
	b.fence()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return
	}
	if !b.promptBegun {
		b.failLocked(agyStopped)
		return
	}
	turn := b.madeWrites
	b.madeWrites++
	b.writes.Add(1)
	keep := func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.prompted // the prompt's write, ordered before this one, ended
	}
	go func() {
		defer b.writes.Done()
		_ = b.sendTo(turn, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": b.session}}, keep, nil, true)
	}()
}

func (b *agyBridge) close() {
	b.closeOn.Do(func() {
		b.mu.Lock()
		b.endLocked()
		b.mu.Unlock()
		_ = b.input.Close() // not behind writeMu: a blocked write must not hold it
		go func() {
			b.writes.Wait()
			close(b.closed)
		}()
	})
}

// settled reports a terminal native outcome; closing the bridge is not one.
func (b *agyBridge) settled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.published || b.failed
}

// finish: the process exited; a missing terminal is a failure.
func (b *agyBridge) finish() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.done {
		b.failLocked("Antigravity ended before its request settled")
	}
}

func (b *agyBridge) fail(why string) { b.mu.Lock(); defer b.mu.Unlock(); b.failLocked(why) }

func (b *agyBridge) failLocked(why string)  { b.stopLocked(why, false) }
func (b *agyBridge) humanLocked(why string) { b.stopLocked(why, true) }

// stopLocked ends the request with a technical failure or a genuine native
// approval/input wait. The input closes after the writes already made: the
// process ends, warm or not, and its session is never resumed unclean.
func (b *agyBridge) stopLocked(why string, human bool) {
	if b.done {
		return
	}
	b.failed = true
	if human {
		b.human = why
	} else {
		b.failure = why
	}
	b.endLocked()
	b.closeAfterWritesLocked()
}

func (b *agyBridge) endLocked() {
	b.done, b.active = true, false
	for rpc, s := range b.steers {
		s.resolveLocked(SteerUnknown)
		delete(b.steers, rpc)
	}
}

func (b *agyBridge) Write(data []byte) (int, error) {
	b.readMu.Lock()
	defer b.readMu.Unlock()
	for rest := data; len(rest) > 0; {
		i := bytes.IndexByte(rest, '\n')
		n := len(rest)
		if i >= 0 {
			n = i
		}
		if len(b.buf)+n > lineMax {
			b.buf = nil
			b.fail("Antigravity sent a protocol line over the size bound")
			return len(data), nil
		}
		b.buf = append(b.buf, rest[:n]...)
		if i < 0 {
			break
		}
		if line := bytes.TrimSpace(b.buf); len(line) > 0 {
			b.event(line)
		}
		b.buf = nil
		rest = rest[i+1:]
	}
	return len(data), nil
}

type acpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const agyDamaged = "Antigravity's result or conversation identity could not be verified; no partial answer was used."

func (b *agyBridge) event(raw []byte) {
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  *acpError       `json:"error"`
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return
	}
	if json.Unmarshal(raw, &m) != nil {
		b.failLocked(agyDamaged)
		return
	}
	hasID := len(m.ID) > 0 && !bytes.Equal(m.ID, []byte("null"))
	switch {
	case m.Method != "" && hasID:
		strictEnv := false
		if !jsonDuplicateKeys(raw) {
			if env, ok := jsonFields(raw, "jsonrpc", "id", "method", "params", "result", "error"); ok {
				if method, ok := jsonField(env, "method"); ok && method == m.Method {
					if idRaw, ok := env["id"]; ok && len(idRaw) > 0 && !bytes.Equal(bytes.TrimSpace(idRaw), []byte("null")) {
						if ver, ok := jsonOptionalString(env, "jsonrpc"); ok && (ver == "" || ver == "2.0") {
							strictEnv = true
						}
					}
				}
			}
		}
		b.requestLocked(m.ID, m.Method, m.Params, strictEnv)
	case m.Method == "session/update":
		b.updateLocked(m.Params)
	case m.Method != "":
		// Other notifications carry no answer.
	case hasID:
		var id int64
		if json.Unmarshal(m.ID, &id) != nil {
			return // not one of this request's ids
		}
		b.responseLocked(id, m.Result, m.Error)
	}
}

// requestLocked answers what agy asks of its client. Nothing is allowed on
// the caller's behalf: a permission is rejected once (never "always") and
// any other request is refused; either way the turn needs a human.
func (b *agyBridge) requestLocked(id json.RawMessage, method string, params json.RawMessage, strictEnv bool) {
	reply := map[string]any{"jsonrpc": "2.0", "id": id}
	why := "Antigravity is waiting for native input; this turn was not retried."
	if method == "session/request_permission" {
		if strictEnv {
			if option := b.mcpApprovalLocked(params); option != "" {
				// The side-effect boundary comes first: once allowed, the call
				// may run, so no fallback may re-run this turn elsewhere.
				b.readyLocked()
				b.approved = true
				reply["result"] = map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": option}}
				b.writeLocked(reply, "Antigravity did not accept the tool approval")
				return
			}
		}
		// reject_once only from a well-formed envelope and request naming
		// this session, a toolCall object, and exactly one reject_once
		// option by an id no other option shares; anything malformed,
		// duplicated or ambiguous is cancelled.
		outcome := map[string]string{"outcome": "cancelled"}
		if strictEnv && !jsonDuplicateKeys(params) {
			if p, ok := jsonFields(params, "sessionId", "toolCall", "options"); ok {
				if session, ok := jsonField(p, "sessionId"); ok && session != "" && session == b.session && acpObject(p["toolCall"]) {
					if options, ok := agyOptions(p["options"]); ok {
						if id, ok := agyUniqueOption(options, "reject_once"); ok {
							outcome = map[string]string{"outcome": "selected", "optionId": id}
						}
					}
				}
			}
		}
		reply["result"] = map[string]any{"outcome": outcome}
		why = "Antigravity could not obtain a native tool approval. Review the request in its native setup; Heimdall did not change permissions or retry it."
	} else {
		reply["error"] = acpError{Code: -32601, Message: "Heimdall does not answer this; it needs a person in the native setup"}
	}
	b.writeLocked(reply, "")
	b.humanLocked(why)
}

// agyMCPKinds are the ACP tool kinds accepted on a call_mcp_tool approval.
// Checked live on agy 1.5.27 (Contabo 2026-12-09): call_mcp_tool sends
// kind "execute", status "pending", and matching args + rawInput. Other
// generic call kinds ("", "other", "fetch") stay admitted; a kind naming
// another operation (read, edit, delete, move, search, think, switch_mode)
// is refused.
var agyMCPKinds = []string{"", "other", "execute", "fetch"}

// agyOpenStatuses are the tool statuses a permission may still be asked in.
var agyOpenStatuses = []string{"", "pending", "in_progress"}

// mcpApprovalLocked returns the allow_once option for the one permission
// Heimdall grants: an employee turn's call_mcp_tool on a server it approved
// (its own list, never model input), in this conversation, while this
// request's prompt runs (never during session/new, session/resume or
// before the prompt was written). agy 1.5.27 asks for every MCP call under
// request-review and ignores settings.json permissions.allow over ACP
// (checked on Contabo 2026-12-09). The request must be unambiguous: no
// duplicate keys (encoding/json's Unicode folding), exact key names at
// every level read, args and rawInput both present and identical field for
// field, an open status, and exactly one allow_once option whose id no
// other option shares. Anything else returns "" and is rejected.
func (b *agyBridge) mcpApprovalLocked(params json.RawMessage) string {
	if len(b.approvedMCP) == 0 || !b.active || !b.prompted || jsonDuplicateKeys(params) {
		return ""
	}
	// Exact keys at every level read: encoding/json would bind "SESSIONID".
	p, ok := jsonFields(params, "sessionId", "toolCall", "options")
	if !ok {
		return ""
	}
	session, sessioned := jsonField(p, "sessionId")
	call, called := jsonFields(p["toolCall"], "name", "kind", "status", "args", "rawInput")
	name, named := jsonField(call, "name")
	kind, kinded := jsonOptionalString(call, "kind")
	status, statused := jsonOptionalString(call, "status")
	if !sessioned || !called || !named || !kinded || !statused || session == "" || session != b.session || name != "call_mcp_tool" ||
		!slices.Contains(agyMCPKinds, kind) || !slices.Contains(agyOpenStatuses, status) {
		return ""
	}
	args, raw := call["args"], call["rawInput"]
	server, ok := agyArg(args, "ServerName")
	tool, toolNamed := agyArg(args, "ToolName")
	if !ok || !toolNamed || server != "mellanni" || !slices.Contains(b.approvedMCP, server) {
		return ""
	}
	rawServer, _ := agyArg(raw, "ServerName")
	rawTool, _ := agyArg(raw, "ToolName")
	if rawServer != server || rawTool != tool || !agySameFields(args, raw) {
		return ""
	}
	options, ok := agyOptions(p["options"])
	if !ok {
		return ""
	}
	option, _ := agyUniqueOption(options, "allow_once")
	return option
}

// agyOption is one ACP permission option, by its exact keys.
type agyOption struct{ id, kind string }

// agyOptions are a permission request's options: a non-empty array of
// objects, each with a string optionId and kind under those exact keys.
func agyOptions(raw json.RawMessage) ([]agyOption, bool) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || len(items) == 0 {
		return nil, false
	}
	out := make([]agyOption, 0, len(items))
	for _, item := range items {
		o, ok := jsonFields(item, "optionId", "kind")
		id, identified := jsonField(o, "optionId")
		kind, kinded := jsonField(o, "kind")
		if !ok || !identified || !kinded {
			return nil, false
		}
		out = append(out, agyOption{id, kind})
	}
	return out, true
}

// agyUniqueOption is the id of the one option of kind: exactly one such
// option, with a non-empty id no other option shares (else it could read
// as that one).
func agyUniqueOption(options []agyOption, kind string) (string, bool) {
	id, found := "", 0
	ids := map[string]int{}
	for _, o := range options {
		ids[o.id]++
		if o.kind == kind {
			id, found = o.id, found+1
		}
	}
	if found != 1 || id == "" || ids[id] != 1 {
		return "", false
	}
	return id, true
}

// agySameFields: two JSON objects are equal, field for field (exact
// numbers), with no field only one carries.
func agySameFields(a, b json.RawMessage) bool {
	decode := func(raw json.RawMessage) (map[string]any, bool) {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&m) != nil || m == nil {
			return nil, false
		}
		return m, true
	}
	x, ok := decode(a)
	y, ok2 := decode(b)
	return ok && ok2 && len(x) == len(y) && reflect.DeepEqual(x, y)
}

// agyMCPServers is ACP's mcpServers for an employee turn: each approved
// business server over HTTP with the turn's signed caller bearer.
func agyMCPServers(servers []employeeServer) []any {
	out := []any{}
	for _, s := range servers {
		out = append(out, map[string]any{"type": "http", "name": s.Name, "url": s.URL, "headers": []any{map[string]string{"name": "Authorization", "value": "Bearer " + s.Token}}})
	}
	return out
}

func (b *agyBridge) updateLocked(raw json.RawMessage) {
	var p struct {
		Session string `json:"sessionId"`
		Update  struct {
			Kind    string `json:"sessionUpdate"`
			Name    string `json:"name"`
			Tool    string `json:"kind"`
			Status  string `json:"status"`
			Content struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	if json.Unmarshal(raw, &p) != nil || !b.active || p.Session != b.session {
		return // a loaded conversation's replay, or not this conversation
	}
	u := p.Update
	switch u.Kind {
	case "user_message_chunk", "agent_thought_chunk", "agent_message_chunk", "tool_call", "tool_call_update":
	default:
		// Session-level (usage_update, session_info_update, setup): it can
		// be the previous turn's and is no evidence this prompt was taken.
		return
	}
	b.readyLocked()
	if !b.running {
		b.running = true
		b.emit(Progress{Phase: "running"})
	}
	switch u.Kind {
	case "agent_message_chunk":
		if u.Content.Type == "text" {
			b.said += len(u.Content.Text)
			b.run.Write([]byte(u.Content.Text))
		}
	case "tool_call":
		// Text before a tool call is commentary, never the answer: only text
		// after the last tool call answers (said stays: the steer fence).
		b.run.reset()
		b.answer = ""
		b.emit(Progress{Phase: "tools", Tool: agyToolName(u.Name, u.Tool)})
	case "tool_call_update":
		if u.Status == "completed" || u.Status == "failed" {
			b.emit(Progress{Phase: "tools", Tool: agyToolName(u.Name, u.Tool), Completed: true, Error: u.Status == "failed"})
		}
	}
}

func (b *agyBridge) emit(p Progress) {
	if b.progress != nil {
		b.progress(p)
	}
}

// agyToolName is a bounded tool identifier (agy's name, else its ACP
// kind); never a title, which can carry the command or its arguments.
func agyToolName(name, kind string) string {
	for _, s := range []string{name, kind} {
		if s != "" && len(s) <= 80 && !strings.ContainsFunc(s, func(c rune) bool {
			return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.')
		}) {
			return s
		}
	}
	return "tool"
}

func (b *agyBridge) responseLocked(id int64, result json.RawMessage, e *acpError) {
	switch {
	case id == b.initID && b.initID != 0:
		b.initID = 0
		if b.errorLocked(e, "Antigravity refused the protocol start") {
			return
		}
		var r struct {
			Version int `json:"protocolVersion"`
			Caps    struct {
				Load    bool                 `json:"loadSession"`
				Prompt  struct{ Image bool } `json:"promptCapabilities"`
				Session struct {
					Resume *struct{} `json:"resume"`
				} `json:"sessionCapabilities"`
				Meta struct {
					Antigravity struct {
						SystemPrompt struct{ Append bool } `json:"systemPrompt"`
					} `json:"antigravity"`
				} `json:"_meta"`
			} `json:"agentCapabilities"`
		}
		if json.Unmarshal(result, &r) != nil || r.Version != 1 {
			b.failLocked("Antigravity does not speak ACP protocol version 1")
			return
		}
		b.imageOK = r.Caps.Prompt.Image
		b.sessionID = b.idLocked()
		params := map[string]any{"cwd": b.dir, "mcpServers": b.mcpServers}
		method := "session/new"
		if b.resume {
			params["sessionId"] = b.session
			switch {
			case r.Caps.Session.Resume != nil:
				method = "session/resume"
			case r.Caps.Load:
				method = "session/load" // its replay arrives before the prompt and is not read
			default:
				b.failLocked("Antigravity cannot continue its saved conversation over ACP")
				return
			}
		}
		// The rules go with every cold start: a resume's append replaces the
		// conversation's earlier one (checked on 1.5.27), so a conversation
		// begun without them, or under older rules, gets the current ones.
		if b.rules != "" {
			if !r.Caps.Meta.Antigravity.SystemPrompt.Append {
				b.failLocked("Antigravity cannot take Heimdall's session rules over ACP (no systemPrompt.append)")
				return
			}
			params["_meta"] = map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]any{"append": b.rules}}}
		}
		b.startMethod = method
		b.writeLocked(acpCall(b.sessionID, method, params), "Antigravity did not accept the conversation start")
	case id == b.sessionID && b.sessionID != 0:
		b.sessionID = 0
		why := "Antigravity could not start a conversation"
		if b.resume {
			why = "Antigravity could not continue its conversation"
		}
		if b.errorLocked(e, why) {
			return
		}
		// A result is an object ({} allowed); session/load's may be null
		// (ACP). Anything else, or undecodable, is not a verified start.
		// A sessionId present must be a conversation id string: null, ""
		// or another type is not one (Go would decode null as "").
		var r map[string]json.RawMessage
		if !acpObject(result) && !(b.startMethod == "session/load" && bytes.Equal(bytes.TrimSpace(result), []byte("null"))) || json.Unmarshal(result, &r) != nil {
			b.failLocked(agyDamaged)
			return
		}
		raw, named := r["sessionId"]
		session := ""
		if named && (json.Unmarshal(raw, &session) != nil || !validAgyConversation(session)) {
			b.failLocked(agyDamaged)
			return
		}
		switch {
		case b.resume && named && session != b.session:
			b.failLocked(agyDamaged)
			return
		case !b.resume:
			if !named || b.session != "" && session != b.session {
				b.failLocked(agyDamaged)
				return
			}
			b.session = session
			if b.sessionOpened != nil && b.sessionOpened(session) != nil {
				b.failLocked("Antigravity session binding failed")
				return
			}
		}
		b.promptLocked()
	case slices.Contains(b.prompts, id):
		if e == nil {
			b.readyLocked() // a refused prompt was not taken: fallback stays open
		}
		b.promptResponseLocked(id, result, e)
	}
}

func validAgyConversation(id string) bool {
	compact := strings.ReplaceAll(id, "-", "")
	_, err := hex.DecodeString(compact)
	return len(id) == 36 && len(compact) == 32 && id[8] == '-' && id[13] == '-' && id[18] == '-' && id[23] == '-' && err == nil
}

// errorLocked ends the request on a refused step: sign-in is the native
// user's, anything else is a technical failure with agy's reason.
func (b *agyBridge) errorLocked(e *acpError, why string) bool {
	if e == nil {
		return false
	}
	msg := strings.ToLower(e.Message)
	if strings.Contains(msg, "authentication required") || strings.Contains(msg, "unauthenticated") || strings.Contains(msg, "not authenticated") {
		b.failLocked("Antigravity requires sign-in for this OS user; sign in natively, then retry.")
		return true
	}
	if m := clip([]byte(redactBearers(e.Message, b.secrets))); m != "" {
		why += ": " + m
	}
	b.failLocked(why)
	return true
}

func (b *agyBridge) promptResponseLocked(id int64, result json.RawMessage, e *acpError) {
	if s := b.steers[id]; s != nil && e != nil {
		delete(b.steers, id)
		b.dropPromptLocked(id)
		if !s.taken {
			// agy refused the steer: the turn goes on, the input stays queued.
			s.resolveLocked(SteerUnsupported)
			b.settleIfOpenLocked()
			return
		}
		// agy ended the request for this steer: its error is the outcome.
		s.resolveLocked(SteerUnknown)
	}
	if b.errorLocked(e, "Antigravity refused the request") {
		return
	}
	var r struct {
		Stop  string          `json:"stopReason"`
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(result, &r) != nil || r.Stop == "" {
		b.failLocked(agyDamaged)
		return
	}
	b.dropPromptLocked(id)
	if s := b.steers[id]; s != nil {
		// The steer's own reply: agy ran the turn with it.
		delete(b.steers, id)
		b.acceptLocked(s)
	}
	if len(b.prompts) > 0 {
		if i := slices.IndexFunc(b.prompts, func(p int64) bool { return p > id }); i >= 0 {
			next := b.steers[b.prompts[i]]
			if r.Stop != "end_turn" || len(r.Usage) > 0 && string(r.Usage) != "null" || next == nil || !next.writing || b.said != next.said {
				// agy finished this prompt itself before it read the steer
				// (or before it was written), or ended it otherwise
				// (cancelled, refusal, max_tokens: never a handover): the
				// request ends with it; a steer whose write began is unknown.
				b.completeLocked(r.Stop)
				return
			}
			// The handover (agy 1.5.18, 1.5.27): a bare end_turn, no usage
			// and no answer text since the steer, because a newer prompt
			// joined the turn. That prompt is taken, accepted once its
			// write succeeded; the earlier text is not the answer.
			next.taken, b.stop = true, r.Stop
			if next.sent {
				b.acceptLocked(next)
			}
			b.run.reset()
			b.answer = ""
			return
		}
		// A newer prompt answered before an older one: keep what it said
		// and wait for the rest of the turn.
		b.keepRunLocked()
		return
	}
	b.completeLocked(r.Stop)
}

// completeLocked ends the request with its own result. A steer still open
// was not taken: one never written returns queued (the linked follow-up);
// one whose write began may have run, so its outcome is unknown (never
// repeated), agy is asked to cancel it (unacknowledged: the request is
// over) and the session is not resumed.
func (b *agyBridge) completeLocked(stop string) {
	b.keepRunLocked()
	b.stop = stop
	for rpc, s := range b.steers {
		delete(b.steers, rpc)
		switch {
		case s.taken && s.sent:
			b.acceptLocked(s)
		case s.taken || s.writing:
			b.late = true
			s.resolveLocked(SteerUnknown)
		default:
			s.resolveLocked(SteerQueued)
		}
	}
	b.prompts = nil
	switch {
	case stop == "cancelled":
		b.failLocked("Antigravity cancelled the run.")
		return
	case stop != "end_turn":
		b.failLocked("Antigravity did not complete the run (" + clip([]byte(strings.ToUpper(stop))) + ").")
		return
	case strings.TrimSpace(b.answer) == "":
		b.failLocked("Antigravity completed without an answer.")
		return
	}
	b.published = true
	b.endLocked()
	if b.late {
		turn := b.madeWrites
		b.madeWrites++
		b.writes.Add(1)
		go func() {
			defer b.writes.Done()
			_ = b.send(turn, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": b.session}}, nil)
		}()
	}
	if !b.warm || b.late {
		b.closeAfterWritesLocked()
	}
	b.answerOnce.Do(func() { close(b.answered) })
}

// keepRunLocked remembers the last nonempty text block; later text can
// replace it.
func (b *agyBridge) keepRunLocked() {
	if text := b.run.String(); strings.TrimSpace(text) != "" {
		b.answer = text
	}
	b.run.reset()
}

func (l *limitedBuffer) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.Reset()
	l.truncated = false
}

func (b *agyBridge) outcome() outcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	o := outcome{failure: b.failure, human: b.human, session: b.session, unsent: !b.promptBegun, approved: b.approved}
	if b.ephemeral {
		o.session = "" // its conversation went with the lease
	}
	if b.published {
		o.answer = b.answer
		if b.late {
			o.unclean = true
			o.warning = "A message reached Antigravity after its answer; Heimdall asked Antigravity to cancel it (not confirmed) and did not re-run it. The session will start fresh."
		}
	}
	return o
}

// acpObject reports a JSON object result (an empty {} included).
func acpObject(raw json.RawMessage) bool {
	var m map[string]json.RawMessage
	return json.Unmarshal(raw, &m) == nil && m != nil
}
