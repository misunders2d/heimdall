package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/fakeharness"
)

// MEL-846: an employee turn's lease (synthetic here: an access-only login
// file) is gone by the time Exited is observable, whatever the outcome, and
// a failed start removes it before Start returns. Hub probes that exited
// right after Exited left per-turn auth.json behind while the release ran in
// a detached goroutine. Leases are stood in for prepareEmployeeTurn (the
// real ones need the root broker); everything else is the production path.

type syntheticLeases struct {
	mu    sync.Mutex
	home  string
	dirs  []string
	fails bool
}

func (s *syntheticLeases) prepare(ctx context.Context, spec Spec, env []string, servers []employeeServer) ([]string, []string, string, func(), error) {
	parent := filepath.Join(s.home, employeeLeaseParents[0])
	if spec.Harness == "pi" {
		parent = filepath.Join(s.home, employeeLeaseParents[1])
	}
	if err := os.MkdirAll(parent, 0700); err != nil {
		return nil, nil, "", nil, err
	}
	dir, err := os.MkdirTemp(parent, spec.Harness+"-")
	if err != nil {
		return nil, nil, "", nil, err
	}
	if err = os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"tokens":{"access_token":"SYNTHETIC_ACCESS"}}`), 0600); err != nil {
		return nil, nil, "", nil, err
	}
	s.mu.Lock()
	s.dirs = append(s.dirs, dir)
	s.mu.Unlock()
	cleanup := func() { os.RemoveAll(dir) }
	if s.fails {
		cleanup()
		return nil, nil, "", nil, errors.New("synthetic lease failure")
	}
	lease := dir
	if spec.Harness == "pi" {
		lease = ""
	}
	return env, nil, lease, cleanup, nil
}

func (s *syntheticLeases) last(t *testing.T) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.dirs) == 0 {
		t.Fatal("no lease was prepared")
	}
	return s.dirs[len(s.dirs)-1]
}

func gone(t *testing.T, what, dir string) {
	t.Helper()
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s: lease %s still present (err=%v)", what, dir, err)
	}
}

// leaseFixture installs the fake engines and swaps in synthetic leases. The
// launch switches to the test's own uid, so Start takes the leased path
// (preflight, a 25-minute limit, no warm reuse) without root.
func leaseFixture(t *testing.T) (string, *syntheticLeases, func(name string) Launch) {
	t.Helper()
	bin, state := fakeharness.Install(t, "claude", "codex", "omp", "pi", "agy")
	// The employee preflight wants the engine world-readable, as on the hub.
	for _, d := range []string{filepath.Dir(bin), bin} {
		if err := os.Chmod(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	// Employee AGY's preflight wants its guard binary employee-runnable too;
	// the test binary's build directory is private.
	oldHook := employeeHookBinary
	employeeHookBinary = func() (string, error) { return filepath.Join(bin, "agy"), nil }
	t.Cleanup(func() { employeeHookBinary = oldHook })
	home := t.TempDir()
	s := &syntheticLeases{home: home}
	old := prepareEmployeeTurn
	prepareEmployeeTurn = s.prepare
	t.Cleanup(func() { prepareEmployeeTurn = old })
	return state, s, func(name string) Launch {
		dir := t.TempDir()
		l := Launch{Home: home, Dir: dir, Path: filepath.Join(bin, name), Env: []string{"HOME=" + home, "PATH=/usr/bin:/bin", "PI_CODING_AGENT_DIR=" + filepath.Join(home, ".pi", "agent")}}
		if name != "pi" { // employee Pi leases without a uid switch too
			l.Cred = &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid()), NoSetGroups: true}
		}
		return l
	}
}

var employeeCaller = Caller{Role: core.RoleEmployee, Principal: core.Principal{Platform: "telegram", ID: "999000111"}, Conv: core.ConvKey{Interface: "telegram", Chat: "999000111"}, Private: true}

func TestEmployeeLeaseRemovedBeforeExited(t *testing.T) {
	state, leases, launchFor := leaseFixture(t)
	for _, name := range []string{"claude", "codex", "omp", "pi", "agy"} {
		t.Run(name, func(t *testing.T) {
			for _, c := range []struct {
				what, prompt string
				stop         bool
				timeout      time.Duration
			}{
				{"success", "synthetic", false, 0},
				{"native failure after ready", "FAILPOST=" + name, false, 0},
				{"non-zero exit before ready", "FAILPRE=" + name, false, 0},
				{"stopped", "HANGPRE=" + name, true, 0},
				{"timed out", "HANGPRE=" + name, false, 3 * time.Second},
			} {
				os.Remove(filepath.Join(state, "hang-pre"))
				ctx := context.Background()
				var cancel context.CancelFunc = func() {}
				if c.timeout > 0 {
					ctx, cancel = context.WithTimeout(ctx, c.timeout)
				}
				r, err := Start(ctx, Spec{Harness: name, Caller: employeeCaller, Launch: launchFor(name), Prompt: c.prompt, Session: Session{ID: NewSessionID(name)}})
				if err != nil && c.timeout > 0 && ctx.Err() != nil {
					// The deadline came before the process started (a slow
					// machine): a failed start, which removes the lease too.
					cancel()
					gone(t, c.what+" before start", leases.last(t))
					continue
				}
				if err != nil {
					cancel()
					t.Fatalf("%s: %v", c.what, err)
				}
				dir := leases.last(t)
				if c.stop {
					waitFile(t, filepath.Join(state, "hang-pre"))
					if _, err := os.Stat(filepath.Join(dir, "auth.json")); err != nil {
						t.Fatalf("%s: lease gone while the process runs: %v", c.what, err)
					}
					r.Cancel()
				}
				res := r.Result()
				<-r.Exited()
				cancel()
				gone(t, c.what, dir)
				switch {
				case c.what == "success" && (res.Failure != "" || res.Answer == ""):
					t.Fatalf("%s: %+v", c.what, res)
				case c.what != "success" && res.Failure == "" && !res.Cancelled:
					t.Fatalf("%s: turn did not fail: %+v", c.what, res)
				}
			}
		})
	}
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Every error return after the lease exists removes it before Start returns.
func TestEmployeeLeaseRemovedOnFailedStart(t *testing.T) {
	_, leases, launchFor := leaseFixture(t)
	for _, name := range []string{"claude", "codex", "omp", "pi", "agy"} {
		t.Run(name, func(t *testing.T) {
			// The session binding fails after the lease (codex and agy bind
			// later, from their own thread/start or session/new answer).
			if name != "codex" && name != "agy" {
				_, err := Start(context.Background(), Spec{Harness: name, Caller: employeeCaller, Launch: launchFor(name), Prompt: "synthetic", Session: Session{ID: NewSessionID(name)}, SessionOpened: func(string) error { return errors.New("synthetic binding failure") }})
				if err == nil || !strings.Contains(err.Error(), "synthetic binding failure") {
					t.Fatalf("binding: %v", err)
				}
				gone(t, "session binding failed", leases.last(t))
			}
			// The engine cannot run: readable but not executable, so the
			// preflight passes and the failure comes after the lease (codex:
			// its MCP catalog inspection; others: the process start).
			l := launchFor(name)
			stub := filepath.Join(filepath.Dir(l.Path), name+"-noexec")
			if err := os.WriteFile(stub, []byte("#!/bin/sh\n"), 0644); err != nil {
				t.Fatal(err)
			}
			l.Path = stub
			if name == "agy" {
				// Employee AGY starts as its sandbox launcher (Heimdall).
				old := employeeHookBinary
				employeeHookBinary = func() (string, error) { return stub, nil }
				defer func() { employeeHookBinary = old }()
			}
			if _, err := Start(context.Background(), Spec{Harness: name, Caller: employeeCaller, Launch: l, Prompt: "synthetic", Session: Session{ID: NewSessionID(name)}}); err == nil {
				t.Fatal("non-executable engine started")
			}
			gone(t, "engine did not start", leases.last(t))
		})
	}
	// A lease that fails part-way leaves nothing and starts nothing.
	leases.fails = true
	if _, err := Start(context.Background(), Spec{Harness: "codex", Caller: employeeCaller, Launch: launchFor("codex"), Prompt: "synthetic", Session: Session{ID: NewSessionID("codex")}}); err == nil {
		t.Fatal("started without a lease")
	}
	gone(t, "lease failed", leases.last(t))
}

// Concurrent turns hold separate leases: one turn's exit never removes
// another's, and each is gone once its own process has exited.
func TestEmployeeLeasesIsolatedAcrossConcurrentTurns(t *testing.T) {
	state, leases, launchFor := leaseFixture(t)
	hung, err := Start(context.Background(), Spec{Harness: "codex", Caller: employeeCaller, Launch: launchFor("codex"), Prompt: "HANGPRE=codex", Session: Session{ID: NewSessionID("codex")}})
	if err != nil {
		t.Fatal(err)
	}
	hungLease := leases.last(t)
	waitFile(t, filepath.Join(state, "hang-pre"))
	var wg sync.WaitGroup
	done := make([]string, 6)
	for i := range done {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := []string{"claude", "codex", "omp"}[i%3]
			r, err := Start(context.Background(), Spec{Harness: name, Caller: employeeCaller, Launch: launchFor(name), Prompt: "synthetic", Session: Session{ID: NewSessionID(name)}})
			if err != nil {
				t.Error(err)
				return
			}
			if res := r.Result(); res.Failure != "" {
				t.Error(res.Failure)
			}
			<-r.Exited()
		}(i)
	}
	wg.Wait()
	leases.mu.Lock()
	all := append([]string(nil), leases.dirs...)
	leases.mu.Unlock()
	if len(all) != 7 {
		t.Fatalf("leases: %d", len(all))
	}
	for _, dir := range all {
		if dir != hungLease {
			gone(t, "finished concurrent turn", dir)
		}
	}
	if _, err := os.Stat(filepath.Join(hungLease, "auth.json")); err != nil {
		t.Fatalf("a running turn lost its lease to another turn's exit: %v", err)
	}
	hung.Cancel()
	<-hung.Exited()
	gone(t, "stopped turn", hungLease)
}

// Employee AGY through Start: the caller's Mellanni server and signed bearer
// reach agy in-band in session/new (never argv), and the session rules are
// the shared AGENTS.md, the policy and the conversation's instructions.
func TestEmployeeAgyStartCarriesMCPAndRules(t *testing.T) {
	state, leases, launchFor := leaseFixture(t)
	useAgents(t, "SHARED-AGENTS")
	t.Setenv(callerTokenKeyEnv, strings.Repeat("k", 32))
	capture := filepath.Join(t.TempDir(), "capture.json")
	l := launchFor("agy")
	l.Env = append(l.Env, "FAKE_CAPTURE_LAUNCH="+capture)
	c := Caller{Role: core.RoleEmployee, Principal: core.Principal{Platform: core.PlatformSlack, Team: "T1", ID: "worker@example.com", Email: "worker@example.com", SlackUserID: "U123ABC"}, Conv: core.ConvKey{Interface: "slack", Chat: "D1"}, Private: true}
	// A stored session (an older Heimdall's) is never resumed or bound: the
	// conversation and the bearer agy keeps in it live only in the lease.
	bound := false
	r, err := Start(context.Background(), Spec{Harness: "agy", Caller: c, Launch: l, Prompt: "synthetic", Instructions: "CONV-RULES", Policy: PolicySnapshot{Text: "OWNER-POLICY", Hash: "h"},
		Session:       Session{ID: "0a0b0c0d-0000-4000-8000-000000000000", Resume: true},
		SessionOpened: func(string) error { bound = true; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	res := r.Result()
	<-r.Exited()
	if res.Failure != "" || res.Answer == "" {
		t.Fatalf("%+v", res)
	}
	if res.SessionID != "" || bound {
		t.Fatalf("employee AGY session kept: %q, bound %v", res.SessionID, bound)
	}
	gone(t, "agy", leases.last(t))
	ins := fakeharness.Inputs(state)
	if len(ins) != 1 || ins[0].Instructions != "SHARED-AGENTS\n\nOWNER-POLICY\n\nCONV-RULES" {
		t.Fatalf("inputs %+v", ins)
	}
	raw, _ := os.ReadFile(filepath.Join(state, "agy-mcp-servers"))
	var servers []struct {
		Type, Name, URL string
		Headers         []struct{ Name, Value string }
	}
	if json.Unmarshal(raw, &servers) != nil || len(servers) != 1 || servers[0].Type != "http" || servers[0].Name != "mellanni" || servers[0].URL != mellanniMCPURL ||
		len(servers[0].Headers) != 1 || servers[0].Headers[0].Name != "Authorization" || !strings.HasPrefix(servers[0].Headers[0].Value, "Bearer hw1.") {
		t.Fatalf("mcpServers %s", raw)
	}
	launched, _ := os.ReadFile(capture)
	if bytes.Contains(launched, []byte("hw1.")) || bytes.Contains(launched, []byte("dangerously")) || !bytes.Contains(launched, []byte("--sandbox")) || !bytes.Contains(launched, []byte(`"--agent","heimdall-employee"`)) {
		t.Fatalf("launch %s", launched)
	}
}
