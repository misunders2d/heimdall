// Package harness runs native agent turns, retaining clean session processes
// through Pool where the native protocol supports multiple turns. Start
// alone remains a one-shot API,
// resuming the conversation's native session, and passes mid-turn input to
// it where the harness supports steering.
//
// The adapters are ported from AgentNet (github.com/misunders2d/agentnet,
// internal/client, revision b26fc68b91f6dd896a9c6c46350ad08b9b25d729,
// Apache-2.0). Native settings, skills, MCP servers and permissions stay the
// run-as user's own, except the opt-in private-owner Slack read gate.
package harness

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

// SteerOutcome is a harness's answer to mid-turn input. Only Accepted means
// the native run took it.
type SteerOutcome string

const (
	SteerAccepted    SteerOutcome = "accepted"    // native acknowledgement observed
	SteerQueued      SteerOutcome = "queued"      // not handed over: no active turn
	SteerUnsupported SteerOutcome = "unsupported" // refused or not steerable: not applied
	SteerUnknown     SteerOutcome = "unknown"     // may have reached the run: never replay
)

// HandedOver reports whether input with this outcome may have reached the
// native run, so it must not be sent again as a follow-up.
func (o SteerOutcome) HandedOver() bool { return o == SteerAccepted || o == SteerUnknown }

// MaxAnswer is the reply text Heimdall keeps from a turn (bytes); longer
// answers are cut. Anything that must arrive whole, such as a checkpoint
// result block, has to fit it.
const MaxAnswer = 256 << 10

const (
	maxAnswer = MaxAnswer
	lineMax   = 4 << 20 // one native protocol line
)

// ExitGrace bounds how long a harness process may keep running after its
// answer (its own shutdown work: OMP took 6-28 s on the development
// machine); then its process group gets SIGTERM, and SIGKILL TermGrace
// later if it is still running. Variables for tests.
var (
	ExitGrace = 60 * time.Second
	TermGrace = 5 * time.Second
)

type sessionStyle int

const (
	sessionDir          sessionStyle = iota // pi/omp: --session-dir DIR --continue
	sessionID                               // claude: --session-id UUID creates, --resume UUID continues
	sessionThread                           // codex: app-server thread/start, thread/resume
	sessionConversation                     // agy acp: session/new names it; session/resume continues
)

type def struct {
	bin   string
	args  []string // native launch, before session arguments
	style sessionStyle
	steer bool
}

// The native launch flags follow AgentNet's Harnesses table: native
// automatic approval/review for owners. Employee controls are appended
// separately. AGY runs `agy acp`, which ignores --mode (checked on 1.5.27);
// owner launches add --dangerously-skip-permissions in Start, never here.
var defs = map[string]def{
	"omp":    {bin: "omp", args: []string{"--mode", "rpc", "--auto-approve"}, style: sessionDir, steer: true},
	"pi":     {bin: "pi", args: []string{"--mode", "rpc"}, style: sessionDir, steer: true},
	"claude": {bin: "claude", args: []string{"-p", "--output-format", "stream-json", "--input-format", "stream-json", "--verbose", "--replay-user-messages", "--permission-mode", "auto"}, style: sessionID, steer: true},
	"codex":  {bin: "codex", args: []string{"app-server"}, style: sessionThread, steer: true},
	"agy":    {bin: "agy", args: []string{"acp"}, style: sessionConversation, steer: true},
}

// Known reports whether name is a supported harness.
func Known(name string) bool { _, ok := defs[name]; return ok }

// Names lists supported harnesses, sorted.
func Names() []string {
	var out []string
	for k := range defs {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Binary is the executable a harness is launched with.
func Binary(name string) string { return defs[name].bin }

// TakesContext reports an engine with a request-local turn-context channel
// (Spec.Context): Pi's context extension, Claude's prompt hook, Codex's
// injected items. OMP and AGY have none: their notes go in the prompt.
func TakesContext(name string) bool { return name == "pi" || name == "claude" || name == "codex" }

// Steering reports whether the harness accepts input mid-turn.
func Steering(name string) bool { return defs[name].steer }

// NewSessionID returns the ID a new native session is created with, or ""
// when the harness names new sessions itself (codex, agy).
func NewSessionID(name string) string {
	switch defs[name].style {
	case sessionDir, sessionID:
		return newUUID()
	}
	return ""
}

// Session is the native session a turn runs in.
type Session struct {
	RecoveryPath string // exact OMP transcript selected at crash recovery
	ID           string // native session ID; pi/omp: session directory name
	Resume       bool   // continue ID; otherwise create a new session
}

// Spec is one turn.
type Spec struct {
	RecordClaudeTools bool               // synchronous metadata hooks on owner chat sessions
	SessionOpened     func(string) error // persist a new native ID before its first input
	SchedulerControl  bool               // trusted live person input, or a router-started owner scheduled run; never MCP work
	// ScheduledJob/ScheduledRun name the scheduled run this turn executes. Only
	// the router sets them, from the scheduler's own run handover; never input.
	ScheduledJob string
	ScheduledRun int64
	// Turn is the router's ID of the turn this input runs (ControlTurn).
	Turn int64

	// Continuation receives native work emitted without a new person input.
	// The callback stays bound to this exact caller, conversation and outbox.
	// A start returns true only after durable acceptance; false stops its process.
	Continuation func(Continuation) bool
	// WarmContext supplies a process-scoped delta only after a valid warm claim.
	// The callback is consumed explicitly at native acknowledgement.
	WarmContext func(*Run, time.Time) (string, func())

	warm       bool
	MCPNotify  func(string)
	OwnerSlack *OwnerSlack
	Progress   func(Progress)
	// NativeCalls (internal, opt-in): named native tool calls decoded from
	// the engine's stream, for a durable dispatch turn only.
	NativeCalls *NativeCalls

	Harness      string
	Prompt       string
	Instructions string // native session instructions (the conversation's rules)
	// Policy is the owner's policy file (APPEND_SYSTEM.md), separate from
	// Instructions and injected ahead of them on every engine but AGY.
	Policy  PolicySnapshot
	agents  string  // employee Claude: the shared AGENTS.md (set by Start)
	Context string  // native per-input context, never user text
	Images  []Image // pictures passed natively, besides their paths in Prompt
	Session Session
	Launch  Launch
	Caller  Caller // required: the process carries the caller's identity
	// OneShot runs the turn in a process of its own that is never retained
	// or reused (scheduled runs), so it never displaces a chat's warm one.
	OneShot bool
	// LiveWorkerOnly makes resume conditional on claiming this exact retained
	// process. A failed claim starts a fresh native session.
	LiveWorkerOnly *Run
	StartContext   context.Context // cancels a pending request, never its retained process lifetime
	Timeout        time.Duration   // the turn's limit instead of run_timeout_seconds, if set
	// Log, if set, gets one metadata line (never native output) when the
	// process is stopped after its answer.
	Log func(string)
}

// Image is a picture passed to the harness natively, as the hub passes
// Telegram photos: inline (Data) to pi, omp, claude and agy (ACP image
// blocks); by Path to codex, which reads the file as the turn's OS user.
// The prompt also names the file, so a harness that cannot see it can open it.
type Image struct {
	Path string
	MIME string
	Data []byte // read from Heimdall's own copy, never from the turn's directory
}

func inlineImages(images []Image) []map[string]any {
	var out []map[string]any
	for _, im := range images {
		out = append(out, map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString(im.Data), "mimeType": im.MIME})
	}
	return out
}

// EndCause distinguishes a user cancellation from a resource limit. It is
// metadata, never permission to replay a turn or resume an interrupted session.
type EndCause string

const (
	CauseStop     EndCause = "stop"
	CauseTimeout  EndCause = "timeout"
	CauseLifetime EndCause = "lifetime"
)

func (c EndCause) Limited() bool { return c == CauseTimeout || c == CauseLifetime }

// Result is how a turn ended. Exactly one of Answer, Failure, NeedsHuman is
// set, unless the turn was cancelled.
type Result struct {
	Answer     string   // Answers joined by a blank line
	Answers    []string // the final text for each input the turn took (the prompt, then each accepted steer), in order
	Failure    string   // technical reason the turn ended without a native outcome
	NeedsHuman string   // native approval or input required; nothing was approved
	Cancelled  bool
	Cause      EndCause
	Ready      bool   // the harness accepted the turn (signalled ready, answered or asked for approval): side effects were possible
	SessionID  string // native session to resume next time, if known
	// Unclean marks an answer whose native session must not be resumed: the
	// harness's work after the answers it kept ended badly (Warning says
	// how), so its session may hold a half-finished turn.
	Unclean bool
	Warning string // safe delivery note; informational warnings alone do not make a session unclean
	// Refusal is set when Claude's native safety check refused a step: the
	// bounded tool name, or "a step" when it is unknown. Never inputs or
	// reasons. The router may hand the turn to another engine.
	Refusal string
	// NotSent: the request provably never reached the engine (AGY: its
	// prompt was never written, e.g. a limit or stop during initialize or
	// session/new), so it cannot have acted. False when unknown.
	NotSent bool
	// Approved: Heimdall allowed a native tool call in this turn (employee
	// AGY's approved business MCP), so a later NeedsHuman must not claim
	// nothing was approved.
	Approved bool
}

// Run is one started native turn.
type Run struct {
	policy           PolicySnapshot // the owner's policy this process was launched with
	contextTaken     func()
	secrets          []string // the turn's bearers, redacted from every result text
	contextOnce      sync.Once
	schedulerControl bool
	turn             int64  // Spec.Turn
	scheduledJob     string // trusted scheduled origin; see Spec.ScheduledJob
	scheduledRun     int64
	controlProcess   *os.File // spawn-time pidfd, control authority only

	continuation func(Continuation) bool
	progress     func(Progress)

	stopRequested atomic.Bool

	pooled     chan struct{}
	retained   atomic.Bool
	worker     *worker
	contextDir string
	// release removes the employee turn's lease (access-only logins and MCP
	// tokens) before exited closes, so a caller that waits on Exited never
	// sees it, and a process that exits right after cannot leak it.
	release      func()
	bridgeCancel context.CancelFunc
	caller       Caller
	harness      string
	cmd          *exec.Cmd
	bridge       bridge
	ctx          context.Context
	cancel       context.CancelFunc
	stderr       limitedBuffer
	done         chan struct{} // Result is final
	exited       chan struct{} // the process has exited
	grace        time.Duration // ExitGrace when started
	term         time.Duration // TermGrace when started
	settle       sync.Once
	result       Result
	log          func(string)
	stop         sync.Once
	cancelled    atomic.Bool
	endMu        sync.Mutex // serializes terminal publication and cancellation
	cause        EndCause
}

type outcome struct {
	answer, failure, human, session string
	answers                         []string // answer, per input; nil: answer is one
	warning                         string   // with an answer: what went wrong after it
	unclean                         bool     // with an answer: do not resume the session
	refusal                         string   // Claude's native safety check refused a step (Result.Refusal)
	atExit                          bool     // the answer was published when the process exited, so its exit status counts
	unsent                          bool     // the request provably never reached native input (AGY: its prompt's write never began)
	approved                        bool     // Heimdall allowed a native tool call this request (Result.Approved)
}

// bridge is one native protocol adapter: it reads the harness's stdout and
// owns its stdin.
type bridge interface {
	io.Writer
	readyCh() <-chan struct{}
	answeredCh() <-chan struct{} // closed once an answer is published; nil: only at exit
	steer(ctx context.Context, id, text string, images []Image) SteerOutcome
	settled() bool // a terminal native outcome was observed
	finish()       // the process exited: a missing terminal is a failure
	close()
	outcome() outcome
}

func sessionArgs(name string, s Session, home string) ([]string, error) {
	d := defs[name]
	if s.Resume && s.ID == "" {
		return nil, errors.New("resume without a native session ID")
	}
	switch d.style {
	case sessionDir:
		if s.ID == "" || strings.ContainsAny(s.ID, `/\`) || s.ID == "." || s.ID == ".." {
			return nil, fmt.Errorf("invalid %s session directory name %q", name, s.ID)
		}
		// An empty directory starts a new session; the same directory resumes.
		dir := filepath.Join(home, ".local", "state", "heimdall", "sessions", name, s.ID)
		if name == "omp" && s.RecoveryPath != "" {
			return []string{"--session-dir", dir, "--resume", s.RecoveryPath}, nil
		}
		return []string{"--session-dir", dir, "--continue"}, nil
	case sessionID:
		if s.ID == "" {
			return nil, errors.New("claude session needs an ID")
		}
		if s.Resume {
			return []string{"--resume", s.ID}, nil
		}
		return []string{"--session-id", s.ID}, nil
	}
	return nil, nil // agy: the conversation is chosen in the protocol
}

// nativeCommand is the program and arguments a turn runs: the native
// engine, except a real employee AGY turn (a lease, a uid switch), which
// runs it through `heimdall hook agy-sandbox --` (agy_sandbox_linux.go).
// No Heimdall binary for the sandbox refuses the launch.
func nativeCommand(spec Spec, args []string) (string, []string, error) {
	if spec.Caller.Role != core.RoleEmployee || spec.Harness != "agy" || leaseUnswitched {
		return spec.Launch.Path, args, nil
	}
	hook, err := employeeHookBinary()
	if err != nil || hook == "" {
		return "", nil, fmt.Errorf("employee AGY sandbox unavailable (%v); launch refused", err)
	}
	return hook, append([]string{"hook", "agy-sandbox", "--", spec.Launch.Path}, args...), nil
}

// Start launches one turn. A returned error means nothing ran.
func Start(ctx context.Context, spec Spec) (*Run, error) {
	if spec.StartContext != nil && spec.StartContext.Err() != nil {
		return nil, spec.StartContext.Err()
	}
	var leaseRelease func() // the employee lease until a started Run owns it
	var employeeDeadline time.Time
	var servers []employeeServer // an employee turn's approved business MCP
	d, ok := defs[spec.Harness]
	if !ok {
		return nil, fmt.Errorf("unknown harness %q", spec.Harness)
	}
	if spec.Launch.Path == "" {
		return nil, fmt.Errorf("%s: no executable resolved", spec.Harness)
	}
	extra, err := sessionArgs(spec.Harness, spec.Session, spec.Launch.Home)
	if err != nil {
		return nil, err
	}
	if spec.Harness == "claude" && spec.Progress != nil {
		extra = append(extra, "--include-partial-messages")
	}
	if spec.Harness == "agy" && spec.Caller.Role == core.RoleOwner {
		// agy acp ignores --mode and asks for permissions an owner's native
		// automatic mode would take (Contabo, 1.5.27): owners run trusted,
		// as Claude's auto mode and OMP's --auto-approve. Employees never.
		extra = append(extra, "--dangerously-skip-permissions")
	}
	slackArgs, err := ownerSlackArgs(spec.Harness, spec.Caller, spec.OwnerSlack, spec.Launch.Env)
	if err != nil {
		return nil, err
	}
	if spec.Harness == "codex" && !spec.Caller.SlackRead && spec.Caller.Role != core.RoleEmployee {
		slackArgs, err = codexDisabledSlackArgs(ctx, spec.Launch)
		if err != nil {
			return nil, err
		}
	}
	extra = append(extra, slackArgs...)
	env, err := WithIdentity(spec.Launch.Env, spec.Caller)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", spec.Harness, err)
	}
	if spec.OwnerSlack != nil {
		for _, ref := range []string{spec.OwnerSlack.ClientIDEnv, spec.OwnerSlack.ClientSecretEnv} {
			filtered := env[:0]
			for _, kv := range env {
				if !strings.HasPrefix(kv, ref+"=") {
					filtered = append(filtered, kv)
				}
			}
			env = filtered
		}
	}
	if spec.Harness == "pi" && spec.Caller.Role != core.RoleEmployee {
		if spec.Caller.SlackRead {
			if err := validatePiSlackConfig(spec.Launch, spec.OwnerSlack); err != nil {
				return nil, err
			}
		}
		env, err = piMCPEnv(spec.Launch, spec.Caller, env)
		if err == nil && envValue(env, "MCP_OAUTH_DIR") == mcpDenyPath && spec.Log != nil {
			spec.Log("Pi MCP disabled: caller scope or private directory unavailable")
		}
		if err == nil && spec.Caller.SlackRead {
			if spec.OwnerSlack == nil {
				return nil, errors.New("missing owner Slack config")
			}
			for name, ref := range map[string]string{"SLACK_CLIENT_ID": spec.OwnerSlack.ClientIDEnv, "SLACK_CLIENT_SECRET": spec.OwnerSlack.ClientSecretEnv} {
				v := envValue(spec.Launch.Env, ref)
				if v == "" {
					return nil, errors.New("owner Slack client environment reference is unset")
				}
				env = append(env, name+"="+v)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("pi MCP scope: %w", err)
		}
	}
	if spec.Caller.Role == core.RoleEmployee {
		if !EmployeeCapable(spec.Harness) {
			_, e := employeeArgs(spec.Harness, spec.Launch, nil, "")
			return nil, e
		}
		// No OS switch (Heimdall already runs as the employee account, never
		// root or the owner): that account's own native logins, no lease.
		// Production switches from root, so it always leases.
		switched := spec.Launch.Cred != nil
		if switched {
			if e := employeeRuntimePreflight(spec.Harness, spec.Launch.Path); e != nil {
				return nil, e
			}
		}
		if employeeLeased(spec) {
			now := time.Now()
			servers = employeeMCPAccess(spec, now)
			// Leave the pool time to record the normal timeout before the hard
			// process deadline. The bearer remains valid through both.
			employeeDeadline = now.Add(min(employeeRunLimit(spec.Timeout)+callerTokenMargin/2, employeeLeaseLimit))
		}
		env = employeeEnv(env, spec.Caller, servers)
		env = setEnv(env, "HEIMDALL_TURN_DIR", spec.Launch.Dir)
		lease := ""
		if spec.Harness == "pi" || switched || leaseUnswitched {
			var leaseArgs []string
			env, leaseArgs, lease, leaseRelease, err = prepareEmployeeTurn(ctx, spec, env, servers)
			extra = append(extra, leaseArgs...)
		}
		if err != nil {
			return nil, err
		}
		// Credentials live only as long as the native process: a start that
		// fails removes them here; a started process's Run removes them as
		// it exits (finishExit), before Exited is observable.
		defer func() {
			if leaseRelease != nil {
				leaseRelease()
			}
		}()
		policy, e := employeeArgs(spec.Harness, spec.Launch, servers, lease)
		if e != nil {
			return nil, e
		}
		extra = append(extra, policy...)
		if spec.Harness == "codex" {
			catalog := spec.Launch
			catalog.Env = env
			disabled, e := employeeCodexMCPArgs(ctx, catalog, servers)
			if e != nil {
				return nil, e
			}
			extra = append(extra, disabled...)
		}
	}
	if spec.Policy.Text != "" {
		extra, env, err = policyLaunch(spec, extra, env)
		if err != nil {
			return nil, err
		}
	}
	// Employee Claude reads no CLAUDE.md (settings sources off) and employee
	// AGY no GEMINI.md (its lease has none): the shared AGENTS.md always
	// goes in their system prompt, policy or not.
	if (spec.Harness == "claude" || spec.Harness == "agy") && spec.Caller.Role == core.RoleEmployee {
		if spec.agents, err = employeeAgents(); err != nil {
			return nil, err
		}
	}
	if spec.SessionOpened != nil && spec.Harness != "codex" && spec.Harness != "agy" {
		if err := spec.SessionOpened(spec.Session.ID); err != nil {
			return nil, fmt.Errorf("%s session binding: %w", spec.Harness, err)
		}
	}
	contextDir, contextArgs, err := prepareContext(spec, extra)
	if err != nil {
		return nil, err
	}
	contextStarted := false
	defer func() {
		if !contextStarted {
			os.RemoveAll(contextDir)
		}
	}()
	extra = contextArgs
	env = setEnv(env, "HD_CONTEXT_DIR", contextDir)
	base := slices.Clone(d.args)
	if spec.Caller.Role == core.RoleEmployee && spec.Harness == "claude" {
		base = base[:len(base)-2]
	}
	path, args, err := nativeCommand(spec, append(base, extra...))
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	if !employeeDeadline.IsZero() {
		cancel()
		runCtx, cancel = context.WithDeadline(ctx, employeeDeadline)
	}
	cmd := exec.CommandContext(runCtx, path, args...)
	cmd.Dir, cmd.Env = spec.Launch.Dir, env
	setProcAttr(cmd, spec.Launch.Cred)
	cmd.WaitDelay = 5 * time.Second
	r := &Run{secrets: serverTokens(servers), policy: spec.Policy, schedulerControl: spec.SchedulerControl, scheduledJob: spec.ScheduledJob, scheduledRun: spec.ScheduledRun, turn: spec.Turn, contextDir: contextDir, caller: spec.Caller, harness: spec.Harness, cmd: cmd, ctx: runCtx, cancel: cancel, done: make(chan struct{}), exited: make(chan struct{}), grace: ExitGrace, term: TermGrace, log: spec.Log}
	r.stderr.max = 4 << 10
	cmd.Stderr = &r.stderr
	var nativeStdin io.Reader
	if spec.warm {
		input, e := cmd.StdinPipe()
		if e != nil {
			cancel()
			return nil, e
		}
		nativeStdin = cmd.Stdin
		cmd.Stdin = &warmInput{WriteCloser: input, start: spec.StartContext}
	}
	bridgeCtx := runCtx
	if spec.warm {
		bridgeCtx, r.bridgeCancel = context.WithCancel(runCtx)
	}
	switch d.style {
	case sessionDir:
		r.bridge, err = newPiRPCBridge(bridgeCtx, cmd, spec.Prompt, spec.Images, spec.Session.ID, spec.Harness == "omp")
	case sessionID:
		r.bridge, err = newClaudeStreamBridge(bridgeCtx, cmd, spec.Prompt, spec.Images, spec.Session.ID)
	case sessionThread:
		r.bridge, err = newCodexBridge(bridgeCtx, cmd, spec.Prompt, spec.Images, spec.Session, spec.sessionRules(), spec.Context)
		if err == nil {
			r.bridge.(*codexBridge).sessionOpened = spec.SessionOpened
		}
	case sessionConversation:
		var b *agyBridge
		employee := spec.Caller.Role == core.RoleEmployee
		session := spec.Session
		if employee {
			// Its conversation (and the caller's bearer agy keeps there)
			// lives only in the turn's lease: always a new one, never bound.
			session = Session{}
		}
		b, err = newAgyBridge(bridgeCtx, cmd, spec.Prompt, spec.Images, session, spec.sessionRules())
		if err == nil {
			b.progress = spec.Progress
			if employee {
				// In-band only: never argv or a config file.
				b.mcpServers, b.approvedMCP = agyMCPServers(servers), serverNames(servers)
				b.ephemeral, b.secrets = true, serverTokens(servers)
			} else {
				b.sessionOpened = spec.SessionOpened
			}
			b.begin()
			r.bridge = b
		}
	}
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%s transport unavailable: %w", spec.Harness, err)
	}
	switch b := r.bridge.(type) {
	case *piRPCBridge:
		b.progress = spec.Progress
		b.telemetry.native = spec.NativeCalls
		if spec.Harness == "pi" && spec.Caller.Private {
			b.mcpNotify = spec.MCPNotify
		}
	case *claudeStreamBridge:
		b.progress = spec.Progress
		b.telemetry.native = spec.NativeCalls
	case *codexBridge:
		b.progress = spec.Progress
		b.telemetry.native = spec.NativeCalls
	}
	r.continuation, r.progress = spec.Continuation, spec.Progress
	cmd.Stdout = r.bridge
	if spec.warm {
		cmd.Stdin = nativeStdin
		w := &worker{current: r, root: r, cmd: cmd, input: bridgeStdin(r.bridge), exited: r.exited}
		r.worker = w
		cmd.Stdout = &workerOutput{w: w}
	}
	if spec.StartContext != nil && spec.StartContext.Err() != nil {
		r.bridge.close()
		cancel()
		return nil, spec.StartContext.Err()
	}
	if err := cmd.Start(); err != nil {
		r.bridge.close()
		cancel()
		return nil, fmt.Errorf("%s did not start: %w", spec.Harness, err)
	}
	r.bindControlProcess()
	r.release, leaseRelease = leaseRelease, nil
	contextStarted = true
	if r.worker != nil {
		go r.worker.wait()
		go r.early()
	} else {
		go r.wait()
	}

	return r, nil
}

func (r *Run) wait() {
	defer r.closeControlProcess()
	go r.early()
	runErr := r.cmd.Wait()
	r.finishExit(runErr)
}

func (r *Run) finishExit(runErr error) {
	defer os.RemoveAll(r.contextDir)
	// Only an observed native outcome supersedes a process error; finish's
	// missing-terminal fallback must not hide an actual exit failure.
	settled := r.bridge.settled()
	r.bridge.finish()
	r.bridge.close()
	stopGroup(r.cmd)
	if r.release != nil {
		// After the process group is stopped, before Exited is observable.
		r.release()
		r.release = nil
	}
	r.endMu.Lock()
	defer r.endMu.Unlock()
	o := r.bridge.outcome()
	if r.cause == "" && r.ctx != nil && errors.Is(r.ctx.Err(), context.DeadlineExceeded) {
		r.cause = CauseTimeout
	}
	res := Result{Answer: o.answer, Answers: o.answers, Failure: o.failure, NeedsHuman: o.human, SessionID: o.session, Warning: o.warning, Unclean: o.unclean, Refusal: o.refusal, Approved: o.approved}
	select {
	case <-r.bridge.readyCh():
		res.Ready = true
	default:
	}
	switch {
	case r.cause.Limited() && settled && res.Answer != "" && res.Failure == "" && res.NeedsHuman == "":
		res.Cause, res.Unclean = r.cause, true
		res.Warning = joinWarnings(res.Warning, "Turn limit reached; published answers kept, session discarded. Work was not re-run; check existing effects before resending.")
	case r.cancelled.Load() || r.ctx.Err() != nil && !settled:
		if r.cause == CauseStop && !settled {
			// An explicit stop can end the process before a native result.
			// The bridge's missing-result fallback is not a native failure.
			res.Failure = ""
		}
		res = Result{Cancelled: true, Cause: r.cause, Failure: res.Failure, NeedsHuman: res.NeedsHuman, Ready: res.Ready, SessionID: res.SessionID, Approved: res.Approved}
	case settled && res.Failure == "" && o.atExit && runErr != nil:
		// The answers stand; the work after them ended in a failed exit.
		res.Unclean = true
		res.Warning = joinWarnings(res.Warning, fmt.Sprintf("%s exited: %v", r.harness, runErr))
	case settled && res.Failure == "":
	case runErr != nil:
		why := fmt.Sprintf("%s exited: %v", r.harness, runErr)
		if res.Failure != "" {
			why = res.Failure + " (" + why + ")"
		}
		if tail := stderrTail(r.stderr.String(), r.secrets); tail != "" {
			why += "; stderr: " + tail
		}
		res.Answer, res.Answers, res.Failure = "", nil, why
	case res.Failure == "" && res.NeedsHuman == "" && strings.TrimSpace(res.Answer) == "":
		res.Failure = r.harness + " finished without an answer"
	}
	if res.Answer != "" || res.NeedsHuman != "" {
		res.Ready = true // it took the turn, even if it never signalled ready
	}
	r.finalize(res)
	close(r.exited)
	r.cancel()
}

// early makes the answer final as soon as the harness published it, as the
// hub resolves a turn at agent_end: the process may take a while to exit
// after its answer, and nothing it does then changes the outcome (wait
// already ranks an observed native outcome above the exit status). The
// process gets ExitGrace to exit by itself, then is stopped.
func (r *Run) early() {
	select {
	case <-r.bridge.answeredCh():
	case <-r.exited:
		return
	}
	r.endMu.Lock()
	if r.cause == "" && r.ctx != nil && errors.Is(r.ctx.Err(), context.DeadlineExceeded) {
		r.cause = CauseTimeout
	}
	o := r.bridge.outcome()
	if r.cancelled.Load() && !r.cause.Limited() || o.atExit {
		r.endMu.Unlock()
		return
	}
	res := Result{Answer: o.answer, Answers: o.answers, SessionID: o.session, Ready: true, Warning: o.warning, Unclean: o.unclean, Refusal: o.refusal}
	if r.cause.Limited() {
		res.Cause, res.Unclean = r.cause, true
		res.Warning = joinWarnings(res.Warning, "Turn limit reached; published answers kept, session discarded. Work was not re-run; check existing effects before resending.")
	}
	r.finalize(res)
	r.endMu.Unlock()
	if r.worker != nil {
		return
	}
	t := time.NewTimer(r.grace)
	defer t.Stop()
	select {
	case <-r.exited:
	case <-t.C:
		r.Stop(fmt.Sprintf("%s after its answer", r.grace))
	}
}

// Stop ends a turn's process: SIGTERM to its process group now, and SIGKILL
// TermGrace later if it is still running. why is logged ("60s after its
// answer"). For a turn that has answered, and for every turn at shutdown;
// Cancel also marks an active turn as cancelled.
func (r *Run) Stop(why string) {
	r.stopRequested.Store(true)
	r.stop.Do(func() { go r.terminate(why) })
}

func (r *Run) terminate(why string) {
	if r.worker != nil {
		r.worker.mu.Lock()
		r.worker.retiring = true
		r.worker.lossLocked(why)
		r.worker.mu.Unlock()
	}
	select {
	case <-r.exited:
		return
	default:
	}
	r.logf("%s process still running %s: SIGTERM to its process group", r.harness, why)
	termGroup(r.cmd)
	t := time.NewTimer(r.term)
	defer t.Stop()
	select {
	case <-r.exited:
	case <-t.C:
		r.logf("%s process still running %s after SIGTERM: SIGKILL", r.harness, r.term)
		r.cancel()
	}
}

func (r *Run) logf(format string, args ...any) {
	if r.log != nil {
		r.log(fmt.Sprintf(format, args...))
	}
}

func (r *Run) finalize(res Result) {
	r.settle.Do(func() {
		switch {
		case res.Answer == "":
			res.Answers = nil
		case len(res.Answers) == 0:
			res.Answers = []string{res.Answer}
		}
		res.Answers = clipAnswers(res.Answers, maxAnswer)
		res.Answer = joinAnswers(res.Answers)
		res.NotSent = res.Answer == "" && res.NeedsHuman == "" && r.PromptUnsent()
		res.Failure = redactBearers(res.Failure, r.secrets)
		res.Warning = redactBearers(res.Warning, r.secrets)
		res.NeedsHuman = redactBearers(res.NeedsHuman, r.secrets)
		r.result = res
		close(r.done)
	})
}

// clipAnswers keeps answers to at most n bytes in all, joined: the answer
// that passes it is cut and marked, later ones are dropped.
func clipAnswers(answers []string, n int) []string {
	total := 0
	for i, a := range answers {
		if i > 0 {
			total += 2
		}
		if total+len(a) > n {
			const mark = "\n[answer truncated by Heimdall]"
			if room := n - total; room > 0 || i == 0 {
				out := slices.Clone(answers[:i+1])
				out[i] = a[:max(0, room)] + mark
				return out
			}
			out := slices.Clone(answers[:i]) // no room left even for the separator
			out[i-1] += mark
			return out
		}
		total += len(a)
	}
	return answers
}

// Harness names the running harness.
func (r *Run) Harness() string { return r.harness }

// Ready is closed once the harness accepted the turn. Before that nothing
// can have happened, so a failure may fall back to another harness.
func (r *Run) Ready() <-chan struct{} { return r.bridge.readyCh() }

// Done is closed when the turn has ended and Result is final: once the
// harness published its answer, or else when its process exited.
func (r *Run) Done() <-chan struct{} { return r.done }

// Exited is closed once the harness process has exited, which can be after
// Done. Another process must not use the same native session before.
func (r *Run) Exited() <-chan struct{} { return r.exited }

// Result is the final outcome; call after Done.
func (r *Run) Result() Result { <-r.done; return r.result }

// PromptUnsent reports that the request provably never reached the engine
// (Result.NotSent). After Cancel it is final for AGY: a stop fences the
// prompt out before Cancel returns.
func (r *Run) PromptUnsent() bool {
	return r.bridge != nil && r.bridge.outcome().unsent
}

// SessionID is the native session as currently known.
func (r *Run) SessionID() string { return r.bridge.outcome().session }

// Cancel stops the turn and its process group.
func (r *Run) Cancel() { r.cancelFor(CauseStop) }

// cancelFor returns false when a limit lost to an already published result.
func (r *Run) cancelFor(cause EndCause) bool {
	r.endMu.Lock()
	if cause.Limited() {
		select {
		case <-r.done:
			r.endMu.Unlock()
			return false
		default:
		}
		o := r.bridge.outcome()
		if !r.cancelled.Load() && o.answer != "" && !o.atExit {
			r.finalize(Result{Answer: o.answer, Answers: o.answers, SessionID: o.session, Ready: true, Warning: o.warning, Unclean: o.unclean, Refusal: o.refusal})
			r.endMu.Unlock()
			return false
		}
	}
	// Explicit stop overrides a pending limit and also retires a worker that
	// published its answer just before the command arrived.
	if !r.cancelled.Load() || cause == CauseStop {
		r.cause = cause
	}
	already := r.cancelled.Swap(true)
	if b, ok := r.bridge.(*agyBridge); ok {
		// Fence before releasing endMu so even a concurrent Cancel that
		// returns on already observes the prompt fenced before returning.
		b.fence()
	}
	r.endMu.Unlock()
	if already {
		return true
	}
	// A warm worker, and AGY on any process (one-shot or capped at zero),
	// gets the native interrupt first: agy acp keeps running the prompt
	// until session/cancel.
	if r.worker != nil || r.harness == "agy" {
		go func() {
			go r.interrupt()
			select {
			case <-r.done:
			case <-time.After(r.term):
			}
			r.Stop("on cancellation")
		}()
	} else {
		r.Stop("on cancellation")
	}
	return true
}

// SteerContext stages metadata separately before the bridge hands over input.
func (r *Run) SteerContext(ctx context.Context, id, text string, images []Image, contextText string) SteerOutcome {
	if r.cancelled.Load() {
		return SteerQueued
	}
	if b, ok := r.bridge.(*codexBridge); ok {
		return b.steerContext(ctx, id, text, images, contextText)
	}
	path, err := stageContext(r.contextDir, text, contextText)
	if err != nil {
		return SteerUnsupported
	}
	result := r.Steer(ctx, id, text, images)
	// Only an accepted steer keeps its handover. An unknown one is fenced
	// too: left staged, a later steer with the same text (a bare "yes")
	// would take this older context; if the native run did take the input
	// late, it goes without its context (the sender was told it is unknown).
	if result != SteerAccepted {
		os.Remove(path)
	}
	return result
}

// Steer passes text, and images where the harness takes them, into the
// running turn. id must be unique per input.
func (r *Run) Steer(ctx context.Context, id, text string, images []Image) SteerOutcome {
	if r.cancelled.Load() {
		return SteerQueued
	}
	if !defs[r.harness].steer {
		return SteerUnsupported
	}
	return r.bridge.steer(ctx, id, text, images)
}

// limitedBuffer keeps the first max bytes written and notes truncation.
type limitedBuffer struct {
	mu        sync.Mutex
	b         strings.Builder
	max       int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := l.max - l.b.Len(); room < len(p) {
		l.truncated = true
		if room > 0 {
			l.b.Write(p[:room])
		}
		return len(p), nil
	}
	return l.b.Write(p)
}

func (l *limitedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// keepAnswer adds one input's final text to the answers kept for earlier
// inputs, if it has any.
func keepAnswer(answers []string, text string) []string {
	if strings.TrimSpace(text) == "" {
		return answers
	}
	return append(answers, text)
}

// joinAnswers is a turn's answer: the final text for each input it was
// given (the prompt, then each accepted steer), in order.
func joinAnswers(answers []string) string { return strings.Join(answers, "\n\n") }

func joinWarnings(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// stderrTail is a failed process's stderr for its failure text: callbacks
// and bearers redacted from the whole text first, then clipped, so a cut
// can never leave part of a secret behind.
func stderrTail(stderr string, secrets []string) string {
	return clip([]byte(redactBearers(core.RedactMCPCallbacks(stderr), secrets)))
}

func clip(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// RespondMCP accepts only the current turn's caller in the same private chat.
// Process tracking retains the first Run, but each warm turn owns a new bridge.
func (r *Run) RespondMCP(ctx context.Context, p core.Principal, conv core.ConvKey, value string) bool {
	if r.worker != nil {
		r.worker.mu.Lock()
		current := r.worker.current
		r.worker.mu.Unlock()
		r = current
	}
	if r.harness != "pi" || !r.caller.Private || p.Key() != r.caller.Principal.Key() || conv.Interface != r.caller.Conv.Interface || conv.Chat != r.caller.Conv.Chat || !core.MCPCallback(value) {
		return false
	}
	b, ok := r.bridge.(*piRPCBridge)
	if !ok {
		return false
	}
	return b.respondMCP(ctx, value)
}

// AcceptContext commits only metadata already handed to an acknowledged input.
func (r *Run) AcceptContext() {
	r.contextOnce.Do(func() {
		if r.contextTaken != nil {
			r.contextTaken()
		}
	})
}
