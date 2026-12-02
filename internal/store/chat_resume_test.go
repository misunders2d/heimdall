package store

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

func TestRunClaimSurvivesCrashBeforeLaunchAndCountsCutoffs(t *testing.T) {
	db := filepath.Join(t.TempDir(), "recovery.db")
	s, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	turn := recordChatCutoff(t, s, core.RoleOwner, core.OriginLive, false, false)
	attempt := 1
	for count := 1; ; count++ {
		// A crash before the claimed run could continue: claimed again.
		for crash := 0; crash < 2; crash++ {
			rec, err := s.RecoverRuns(chatTestNotice, nil)
			if err != nil || len(rec.Chat) != 1 || len(rec.Turns) != 0 || rec.Chat[0].Turn != turn || rec.Chat[0].Attempt != attempt {
				t.Fatalf("cutoff %d: %+v %v", count, rec, err)
			}
			if count == 1 && rec.Chat[0].Session != "aa11" {
				t.Fatalf("session: %+v", rec.Chat[0])
			}
			s.Close()
			if s, err = Open(db); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.ContinueTurn(turn, attempt, Continue{Next: "codex", Failed: []string{"claude"}, InDoubt: []string{"bash"}})
		if err != nil {
			t.Fatal(err)
		}
		if got.Cutoffs != count || got.GiveUp != (count == RestartLimit) {
			t.Fatalf("cutoff %d: %+v", count, got)
		}
		if got.GiveUp {
			if got.Attempt != attempt {
				t.Fatalf("give-up bumped the attempt: %+v", got)
			}
			break
		}
		if got.Attempt != attempt+1 || !slices.Equal(got.InDoubt, []string{"bash"}) {
			t.Fatalf("next attempt: %+v", got)
		}
		// The old attempt is fenced: none of its writes land.
		if _, err := s.EndTurn(turn, attempt, conv, "x:u", TurnEnd{State: TurnDone, ItemState: InDone}); !errors.Is(err, ErrStaleAttempt) {
			t.Fatalf("stale end: %v", err)
		}
		if err := s.BindTurn(turn, attempt, conv, "x:u", "omp", "zz"); !errors.Is(err, ErrStaleAttempt) {
			t.Fatalf("stale bind: %v", err)
		}
		attempt = got.Attempt
		rec, err := s.RecoverRuns(chatTestNotice, nil)
		if err != nil || len(rec.Chat) != 1 || rec.Chat[0].Next != "codex" || !slices.Equal(rec.Chat[0].Failed, []string{"claude"}) {
			t.Fatalf("engine choice lost: %+v %v", rec, err)
		}
	}
	if _, err := s.EndTurn(turn, attempt, conv, "x:u", TurnEnd{State: TurnFailed, ItemState: InFailed}); err != nil {
		t.Fatal(err)
	}
	if rec, err := s.RecoverRuns(chatTestNotice, nil); err != nil || len(rec.Chat)+len(rec.Turns) != 0 {
		t.Fatalf("ended run recovered again: %+v %v", rec, err)
	}
	s.Close()
}

func TestContinueTurnProgressAndCleanShutdown(t *testing.T) {
	s := open(t)
	turn := recordChatCutoff(t, s, core.RoleOwner, core.OriginLive, false, false)
	step := func(attempt int, c Continue) Continued {
		t.Helper()
		got, err := s.ContinueTurn(turn, attempt, c)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := step(1, Continue{})
	got = step(got.Attempt, Continue{})
	if got.Cutoffs != 2 {
		t.Fatalf("%+v", got)
	}
	got = step(got.Attempt, Continue{Progress: true})
	if got.Cutoffs != 0 {
		t.Fatalf("progress did not reset: %+v", got)
	}
	// A clean shutdown counts neither way; its mark is cleared.
	if err := s.MarkShutdown(); err != nil {
		t.Fatal(err)
	}
	if rec, err := s.RecoverRuns(chatTestNotice, nil); err != nil || len(rec.Chat) != 1 {
		t.Fatalf("shutdown mark: %+v %v", rec, err)
	}
	got = step(got.Attempt, Continue{})
	if got.Cutoffs != 0 || got.GiveUp {
		t.Fatalf("shutdown counted: %+v", got)
	}
	for i := 1; i < RestartLimit; i++ {
		got = step(got.Attempt, Continue{})
	}
	if got.Cutoffs != RestartLimit-1 || got.GiveUp {
		t.Fatalf("%+v", got)
	}
	if got = step(got.Attempt, Continue{}); !got.GiveUp {
		t.Fatalf("no give-up at the cap: %+v", got)
	}
}

func TestStopResetAndJobFencesEndContinuation(t *testing.T) {
	s := open(t)
	turn := recordChatCutoff(t, s, core.RoleOwner, core.OriginLive, false, false)
	if err := s.FenceChatResume(turn); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ContinueTurn(turn, 1, Continue{}); !errors.Is(err, ErrFenced) {
		t.Fatalf("stopped run continued: %v", err)
	}
	if rec, err := s.RecoverRuns(chatTestNotice, nil); err != nil || len(rec.Chat) != 0 || len(rec.Turns) != 1 || !rec.Turns[0].Stopped {
		t.Fatalf("stopped run claimed: %+v %v", rec, err)
	}
	// The stop was answered: the restart only ends the turn, with no notice.
	var state string
	var notices int
	if err := s.db.QueryRow(`SELECT state,(SELECT count(*) FROM outbound) FROM turns WHERE id=?`, turn).Scan(&state, &notices); err != nil || state != TurnCancelled || notices != 0 {
		t.Fatalf("stopped turn %q, %d notices: %v", state, notices, err)
	}
}

func TestChatRecoveryExcludesWakeScheduledEmployeeAndStoppedTurns(t *testing.T) {
	for _, tc := range []struct {
		name, origin string
		role         core.Role
		control      bool
		stopped      bool
	}{
		{"wake", core.OriginCommitment, core.RoleOwner, false, false},
		{"scheduled", core.OriginScheduled, core.RoleOwner, false, false},
		{"employee", core.OriginLive, core.RoleEmployee, false, false},
		{"control", core.OriginLive, core.RoleOwner, true, false},
		{"stopped", core.OriginLive, core.RoleOwner, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t)
			turn := recordChatCutoff(t, s, tc.role, tc.origin, tc.control, tc.stopped)
			rec, err := s.RecoverRuns(chatTestNotice, nil)
			if err != nil || len(rec.Chat) != 0 || len(rec.Turns) != 1 || rec.Turns[0].Turn != turn || rec.Turns[0].Cutoffs != 0 {
				t.Fatalf("excluded recovery: %+v %v", rec, err)
			}
			if _, clean, err := s.Session(chatCutoffConv(tc.origin), "x:u", "claude"); err != nil || clean {
				t.Fatalf("excluded session became clean: %v %v", clean, err)
			}
		})
	}
}

func recordChatCutoff(t *testing.T, s *Store, role core.Role, origin string, control, stop bool) int64 {
	t.Helper()
	in := msg("1")
	in.Conv, in.Origin, in.MCPControl = chatCutoffConv(origin), origin, control
	if origin == core.OriginCommitment {
		in.Review = &core.Review{Issue: "MEL-1", Key: in.MsgID, Target: conv, Work: true}
	}
	if origin == core.OriginScheduled {
		in.Run = &core.ScheduledRun{Job: "job"}
	}
	row, _, err := s.AddInbound(in)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.StartTurn(in.Conv, role, "x:u", in.MsgID, []int64{row.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BindTurn(id, 1, in.Conv, "x:u", "claude", "aa11"); err != nil {
		t.Fatal(err)
	}
	if stop {
		if err := s.FenceChatResume(id); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func chatCutoffConv(origin string) core.ConvKey {
	key := conv
	switch origin {
	case core.OriginCommitment:
		key.Chat = core.ReviewChat("MEL-1")
	case core.OriginScheduled:
		key.Chat = core.SchedChat("job")
	}
	return key
}

func chatTestNotice(t Interrupted) core.Outbound {
	return core.Outbound{Conv: t.Conv, ReplyTo: t.ReplyTo, Text: "interrupted"}
}

// An owner's scheduled agent run cut off by a restart is claimed to
// continue as the same run; a pause or stop committed first fences it.
func TestJobRunClaimAndPauseStopFences(t *testing.T) {
	for _, fence := range []string{"", "pause", "stop"} {
		t.Run("fence="+fence, func(t *testing.T) {
			s := open(t)
			p := core.Principal{Platform: "telegram", ID: "1"}
			k := core.ConvKey{Interface: "telegram", Chat: "1"}
			j := Job{ID: "jtest", Creator: p, CreatedIn: k, CreatedPrivate: true, State: JobActive, Def: `{}`}
			if err := s.AnswerCommand(0, k, CommandEnd{Job: &JobChange{Add: &j}}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.CreateRun(Run{Job: j.ID, Version: 1, Slot: "slot", Due: time.Now(), State: RunPending}, "", time.Time{}); err != nil {
				t.Fatal(err)
			}
			runs, err := s.Runs(RunFilter{Job: j.ID})
			if err != nil || len(runs) != 1 {
				t.Fatal(runs, err)
			}
			sched := core.ConvKey{Interface: "telegram", Chat: core.SchedChat(j.ID)}
			row, err := s.StartRun(runs[0], core.Inbound{Conv: sched, From: p, MsgID: "run", Origin: core.OriginScheduled, Run: &core.ScheduledRun{Job: j.ID, Run: runs[0].ID, Target: k}})
			if err != nil {
				t.Fatal(err)
			}
			turn, err := s.StartTurn(sched, core.RoleOwner, p.Key(), "run", []int64{row.ID})
			if err != nil {
				t.Fatal(err)
			}
			switch fence {
			case "pause":
				err = s.AnswerCommand(0, k, CommandEnd{Job: &JobChange{FenceJob: j.ID}})
			case "stop":
				err = s.AnswerCommand(0, k, CommandEnd{Job: &JobChange{CancelRuns: j.ID}})
			}
			if err != nil {
				t.Fatal(err)
			}
			rec, err := s.RecoverRuns(chatTestNotice, nil)
			if err != nil {
				t.Fatal(err)
			}
			if claimed := len(rec.Chat) == 1 && rec.Chat[0].Turn == turn && rec.Chat[0].Inputs[0].Run.Run == runs[0].ID; claimed != (fence == "") {
				t.Fatalf("claimed=%v: %+v", claimed, rec)
			}
			if fence != "" {
				if _, err := s.ContinueTurn(turn, 1, Continue{}); !errors.Is(err, ErrFenced) {
					t.Fatalf("fenced run continued: %v", err)
				}
			}
		})
	}
}

// The launch boundary is the one fence: once a stop, reset or job change is
// committed no attempt launches (LaunchTurn), while a launched attempt's own
// binds (BindTurn) still land, so a pause lets it finish.
func TestLaunchTurnFenced(t *testing.T) {
	s := open(t)
	turn := recordChatCutoff(t, s, core.RoleOwner, core.OriginLive, false, true)
	if err := s.LaunchTurn(turn, 1, conv, "x:u", "codex", "bb22"); !errors.Is(err, ErrFenced) {
		t.Fatalf("fenced launch: %v", err)
	}
	if err := s.BindTurn(turn, 1, conv, "x:u", "claude", "aa12"); err != nil {
		t.Fatalf("launched attempt's bind: %v", err)
	}
	if _, err := s.ContinueTurn(turn, 1, Continue{Next: "codex"}); !errors.Is(err, ErrFenced) {
		t.Fatalf("fenced continue: %v", err)
	}
}

// The first engine is kept with the turn from its start (a one-message pin
// included): a restart before it binds starts there again.
func TestStartTurnKeepsFirstEngine(t *testing.T) {
	s := open(t)
	row, _, err := s.AddInbound(msg("1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTurnOn(conv, core.RoleOwner, "x:u", "1", []int64{row.ID}, "claude"); err != nil {
		t.Fatal(err)
	}
	rec, err := s.RecoverRuns(chatTestNotice, nil)
	if err != nil || len(rec.Chat) != 1 || rec.Chat[0].Next != "claude" || rec.Chat[0].Harness != "" {
		t.Fatalf("first engine lost: %+v %v", rec, err)
	}
}

// Native background work of a request whose owner run is claimed is ended
// silently and named to the continuing engine; standalone background work
// keeps its notice.
func TestRecoverSilencesClaimedRunsBackground(t *testing.T) {
	s := open(t)
	turn := recordChatCutoff(t, s, core.RoleOwner, core.OriginLive, false, false)
	if _, err := s.StartContinuation(conv, core.RoleOwner, "x:u", "1", "claude", "aa11"); err != nil {
		t.Fatal(err)
	}
	other := conv
	other.Chat = "other"
	if _, err := s.StartContinuation(other, core.RoleOwner, "x:u", "9", "claude", "cc33"); err != nil {
		t.Fatal(err)
	}
	var noticed []core.ConvKey
	rec, err := s.RecoverRuns(func(i Interrupted) core.Outbound {
		noticed = append(noticed, i.Conv)
		return core.Outbound{Conv: i.Conv, Text: "background interrupted"}
	}, nil)
	if err != nil || len(rec.Chat) != 1 || rec.Chat[0].Turn != turn || !slices.Equal(rec.Chat[0].Background, []string{"claude"}) || len(rec.Turns) != 2 {
		t.Fatalf("%+v %v", rec, err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM outbound WHERE text='background interrupted'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("notices %d %v (%v)", n, err, noticed)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM turns WHERE state=?`, TurnInterrupted).Scan(&n); err != nil || n != 2 {
		t.Fatalf("interrupted background turns %d %v", n, err)
	}
}

// Live work lists every job run running or waiting to start, a running
// watch check without a turn included.
func TestLiveJobsListsEveryRun(t *testing.T) {
	s := open(t)
	p := core.Principal{Platform: "telegram", ID: "1"}
	k := core.ConvKey{Interface: "telegram", Chat: "1"}
	for _, id := range []string{"jagent", "jwatch", "jlater"} {
		j := Job{ID: id, Name: id + "-name", Creator: p, CreatedIn: k, CreatedPrivate: true, State: JobActive, Def: `{}`}
		if err := s.AnswerCommand(0, k, CommandEnd{Job: &JobChange{Add: &j}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateRun(Run{Job: id, Version: 1, Slot: "slot", Due: time.Now(), State: RunPending}, "", time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	runs, _ := s.Runs(RunFilter{Job: "jagent"})
	if _, err := s.StartRun(runs[0], core.Inbound{Conv: core.ConvKey{Interface: "telegram", Chat: core.SchedChat("jagent")}, From: p, MsgID: "run", Origin: core.OriginScheduled, Run: &core.ScheduledRun{Job: "jagent", Run: runs[0].ID, Target: k}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE job_runs SET state=? WHERE job_id='jwatch'`, RunRunning); err != nil {
		t.Fatal(err)
	}
	got, err := s.LiveJobs()
	if err != nil || len(got) != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	running := map[string]bool{}
	for _, j := range got {
		running[j.Name] = j.Running
	}
	if !running["jagent-name"] || !running["jwatch-name"] || running["jlater-name"] {
		t.Fatalf("%+v", got)
	}
}
