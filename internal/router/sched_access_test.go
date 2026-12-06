package router

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/scheduler"
	"github.com/misunders2d/heimdall/internal/store"
)

// schedAccessEnv is a router with the scheduler on, on a telegram-named
// interface, whose callers are decided by Pi access files (the owner is
// telegram:42, ADMIN_USER_IDS). The scheduler reads its own copy of the
// files, which the test can break: the router's routing check (which holds
// a stored message while the files are unreadable) passes, and the outage
// is met where a run's turn starts (Scheduler.Admit), as when the files
// break while a routed run waits for its turn.
type schedAccessEnv struct {
	*env
	sched   core.Access
	write   func(white string)
	cfg     scheduler.Config
	running bool
}

func accessFiles(t *testing.T, dir, white string) {
	t.Helper()
	for name, data := range map[string]string{"whitelist.json": white, "blacklist.json": `{}`, "admins.json": `{}`, "identities.json": `{}`, "capabilities.json": `{}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func newSchedAccessEnv(t *testing.T) *schedAccessEnv {
	t.Helper()
	e := setup(t, core.ModeCorporate, []string{"omp"}, "omp")
	e.stop() // setup's router: this env boots its own
	t.Setenv("ADMIN_USER_IDS", "42")
	routing, sched := t.TempDir(), t.TempDir()
	accessFiles(t, routing, `{"users":[]}`)
	accessFiles(t, sched, `{"users":[]}`)
	e.opt.Access = core.Access{Mode: core.ModeCorporate, Dir: routing}
	s := &schedAccessEnv{env: e, sched: core.Access{Mode: core.ModeCorporate, Dir: sched}, write: func(white string) { accessFiles(t, sched, white) },
		cfg: scheduler.Config{DefaultTZ: "UTC", MaxConcurrent: 2, PerCreator: 1, GraceRecurring: 2 * time.Hour, GraceOneOff: 24 * time.Hour, PauseAfter: 3, Interfaces: []string{"telegram"}}}
	s.boot()
	t.Cleanup(s.halt)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(s.logs.String())
		}
	})
	return s
}

// halt stops the router and closes its store (once per boot).
func (s *schedAccessEnv) halt() {
	if !s.running {
		return
	}
	s.running = false
	s.cancel()
	<-s.done
	s.st.Close()
	stopOnce.Store(s.st, true) // setup's own cleanup must not wait again
}

// offline runs f on the database while the router is stopped.
func (s *schedAccessEnv) offline(f func(st *store.Store)) {
	s.t.Helper()
	s.halt()
	st, err := store.Open(s.dbPath)
	if err != nil {
		s.t.Fatal(err)
	}
	s.st = st
	f(st)
	st.Close()
	stopOnce.Store(st, true)
}

func (s *schedAccessEnv) boot() {
	st, err := store.Open(s.dbPath)
	if err != nil {
		s.t.Fatal(err)
	}
	s.st, s.f = st, newFakeIface()
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel, s.done = cancel, make(chan error, 1)
	s.opt.Jobs = scheduler.New(s.cfg, st, s.sched, log.New(s.logs, "", 0))
	r := New(s.opt, st, namedFakeIface{s.f, "telegram"})
	r.accessRetry = 20 * time.Millisecond
	r.contBackoff = 5 * time.Millisecond
	s.r = r
	s.running = true
	go func() { s.done <- r.Run(ctx) }()
}

// handOver hands run over as the due loop does (its start message stored,
// the run running), with the router stopped; turn also starts its turn, as
// if a restart cut that turn off. It returns the message row.
func (s *schedAccessEnv) handOver(id string, run store.Run, msg string, turn bool) store.InboundRow {
	s.t.Helper()
	row, err := s.st.StartRun(run, core.Inbound{Conv: core.ConvKey{Interface: "telegram", Chat: core.SchedChat(id)}, MsgID: msg, From: accessBoss, Origin: core.OriginScheduled, Text: "check things", At: time.Now(),
		Run: &core.ScheduledRun{Job: id, Run: run.ID, Target: accessChat}})
	if err != nil {
		s.t.Fatal(err)
	}
	if turn {
		if _, err := s.st.StartTurn(row.Conv, core.RoleOwner, accessBoss.Key(), row.MsgID, []int64{row.ID}, ""); err != nil {
			s.t.Fatal(err)
		}
	}
	return row
}

func (s *schedAccessEnv) run(id string) store.Run {
	s.t.Helper()
	runs, err := s.st.Runs(store.RunFilter{Job: id})
	if err != nil || len(runs) != 1 {
		s.t.Fatalf("runs %+v %v", runs, err)
	}
	return runs[0]
}

// addJob creates the owner's job in his private chat while the files read.
func (s *schedAccessEnv) addJob() string {
	s.t.Helper()
	s.f.in <- core.Inbound{Conv: accessChat, MsgID: "add", From: accessBoss, Origin: core.OriginLive, Private: true,
		Text: `!job add {"name":"nightly","schedule":{"cron":["0 3 * * *"]},"to":"tg:42","prompt":"check things"}`}
	s.reply()
	jobs, _ := s.st.Jobs(store.JobFilter{})
	if len(jobs) != 1 || jobs[0].State != store.JobActive {
		s.t.Fatalf("job not created: %+v", jobs)
	}
	return jobs[0].ID
}

// Finding R2-1: unreadable access files at a scheduled owner run's turn
// start are no denial and no cutoff. The router must not continue the run
// as a durable cutoff (that spends its no-progress tries, gives up and
// counts a job failure): the turn ends and Scheduler.End returns the run to
// pending as the same attempt, however often it happens (past the give-up
// limit of 5 and pause_after 3). A run already continuing (recovery state
// stored with its turn) waits in place instead, keeping that state. Both
// run once the files read again.
func TestScheduledRunAccessOutageAtTurnStart(t *testing.T) {
	t.Run("first attempt returns to pending", func(t *testing.T) {
		s := newSchedAccessEnv(t)
		id := s.addJob()
		s.offline(func(st *store.Store) {
			if _, err := st.CreateRun(store.Run{Job: id, Version: 1, Slot: "manual:1", Due: time.Now(), Trigger: "manual", State: store.RunPending}, "", time.Time{}); err != nil {
				t.Fatal(err)
			}
		})
		s.write(`{"users":[`) // mid-rewrite
		for round := 0; round < 6; round++ {
			s.offline(func(*store.Store) {
				run := s.run(id)
				if run.State != store.RunPending || run.Attempt != 0 {
					t.Fatalf("round %d: run %+v, want pending attempt 0", round, run)
				}
				s.handOver(id, run, fmt.Sprintf("run:%d:0.r%d", run.ID, round), false)
			})
			s.boot()
			eventuallyTrue(t, "run back to pending", func() bool {
				r := s.run(id)
				return r.State != store.RunRunning
			})
			s.noReply(100 * time.Millisecond)
			run := s.run(id)
			j, _, _ := s.st.Job(id)
			if run.State != store.RunPending || run.Attempt != 0 || j.State != store.JobActive || j.Fails != 0 {
				t.Fatalf("round %d: run %+v job %s fails %d", round, run, j.State, j.Fails)
			}
		}
		s.halt()
		s.write(`{"users":[]}`)
		s.boot()
		out := s.reply()
		if out.Conv != accessChat || strings.Contains(out.Text, "Stopped after") || strings.Contains(out.Text, "— heimdall") {
			t.Fatalf("delivered %+v", out)
		}
		want(t, out, `last="check things"`)
		eventuallyTrue(t, "run ok", func() bool { return s.run(id).State == store.RunOK })
		if r, j := s.run(id), s.job(id); r.Attempt != 0 || j.State != store.JobActive || j.Fails != 0 {
			t.Fatalf("after access returned: run %+v job %s fails %d", r, j.State, j.Fails)
		}
	})
	t.Run("continuing run waits in place", func(t *testing.T) {
		s := newSchedAccessEnv(t)
		id := s.addJob()
		s.offline(func(st *store.Store) {
			if _, err := st.CreateRun(store.Run{Job: id, Version: 1, Slot: "manual:1", Due: time.Now(), Trigger: "manual", State: store.RunPending}, "", time.Time{}); err != nil {
				t.Fatal(err)
			}
			run := s.run(id)
			s.handOver(id, run, fmt.Sprintf("run:%d:0", run.ID), true) // cut off by a restart
		})
		s.write(`{"users":[`)
		s.boot()
		eventuallyTrue(t, "continued attempt waits", func() bool { return strings.Contains(s.logs.String(), "waits: access files unavailable") })
		s.noReply(300 * time.Millisecond)
		if r := s.run(id); r.State != store.RunRunning {
			t.Fatalf("continuing run settled during the outage: %+v", r)
		}
		db, err := sql.Open("sqlite", "file:"+s.dbPath+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var cutoffs int
		if err := db.QueryRow(`SELECT restart_count FROM turns WHERE state=?`, store.TurnRunning).Scan(&cutoffs); err != nil || cutoffs > 1 {
			t.Fatalf("outage counted as cutoffs: %d %v", cutoffs, err)
		}
		s.write(`{"users":[]}`)
		out := s.reply()
		if out.Conv != accessChat || strings.Contains(out.Text, "Stopped after") {
			t.Fatalf("delivered %+v", out)
		}
		eventuallyTrue(t, "run ok", func() bool { return s.run(id).State == store.RunOK })
		if j := s.job(id); j.State != store.JobActive || j.Fails != 0 {
			t.Fatalf("job %s fails %d", j.State, j.Fails)
		}
	})
}

func (s *schedAccessEnv) job(id string) store.Job {
	j, _, _ := s.st.Job(id)
	return j
}
