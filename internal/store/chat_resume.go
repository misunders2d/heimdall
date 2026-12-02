package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

// RestartLimit is how many cutoffs in a row without durable progress an
// owner run survives. The next one gives up.
const RestartLimit = 5

// ErrStaleAttempt: the turn is no longer running, or a newer attempt of it
// owns it. Nothing was written.
var ErrStaleAttempt = errors.New("turn attempt is no longer current")

// ChatResume is a running owner run a restart cut off, claimed to continue
// as the same turn: an owner's live chat turn, or an owner's scheduled agent
// run. The router reads its native record, counts the cutoff (ContinueTurn)
// and starts the next attempt.
type ChatResume struct {
	Interrupted
	Attempt   int
	Session   string // the cut-off attempt's native session on Harness, if bound
	Started   time.Time
	AttemptAt time.Time    // when the cut-off attempt began
	Shutdown  bool         // the cutoff was Heimdall's own clean shutdown
	Inputs    []InboundRow // the run's messages: original, accepted steers, unconfirmed steers
	Next      string       // engine chosen for the next attempt, if any
	Failed    []string     // engines that failed in this run
}

// claimRun claims a running owner run for continuation, or returns nil:
// the turn is then interrupted as before (employees, reviews, detached
// native work, stopped or reset runs, MCP control turns).
func claimRun(tx *sql.Tx, t *Interrupted) (*ChatResume, error) {
	if t.Role != core.RoleOwner || t.Messages == 0 || t.Conv.IsReview() {
		return nil, nil
	}
	var started, attemptAt int64
	var shutdown, noResume, attempt int
	var session, next, failed string
	err := tx.QueryRow(`SELECT t.started_at,t.attempt_at,t.shutdown,t.no_resume,t.attempt,t.next_harness,t.failed_harnesses,
	coalesce((SELECT s.native_id FROM sessions s WHERE s.iface=t.iface AND s.chat=t.chat AND s.thread=t.thread AND s.principal=t.principal AND s.harness=t.harness AND t.harness<>''),'')
	FROM turns t WHERE t.id=?`, t.Turn).Scan(&started, &attemptAt, &shutdown, &noResume, &attempt, &next, &failed, &session)
	if err != nil || noResume != 0 {
		return nil, err
	}
	rows, err := tx.Query("SELECT "+inboundColumns+" FROM inbound WHERE turn_id=? AND state IN (?,?,?) ORDER BY id", t.Turn, InRunning, InSteered, InUnconfirmed)
	if err != nil {
		return nil, err
	}
	inputs, err := readInbounds(rows)
	if err != nil {
		return nil, err
	}
	if len(inputs) == 0 || inputs[0].MsgID != t.ReplyTo || inputs[0].State != InRunning {
		return nil, nil
	}
	if first := inputs[0]; first.Run != nil {
		// An owner's scheduled agent run: its one message, its run still
		// current. A stopped or settled run is not continued.
		var state string
		var inbound int64
		err := tx.QueryRow(`SELECT state,coalesce(inbound_id,0) FROM job_runs WHERE id=?`, first.Run.Run).Scan(&state, &inbound)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (state != RunRunning || inbound != first.ID) {
			return nil, nil
		}
		if err != nil || len(inputs) != 1 || first.Review != nil || first.MCPControl || first.Origin != core.OriginScheduled || !t.Conv.IsSched() {
			return nil, err
		}
	} else {
		if t.Conv.IsSched() {
			return nil, nil
		}
		for _, row := range inputs {
			if row.Origin != core.OriginLive || row.Run != nil || row.Review != nil || row.MCPControl || row.From.Key() != t.Principal || row.Conv != t.Conv {
				return nil, nil
			}
		}
	}
	if attemptAt == 0 {
		attemptAt = started
	}
	return &ChatResume{Interrupted: *t, Attempt: attempt, Session: session, Started: time.UnixMilli(started), AttemptAt: time.UnixMilli(attemptAt), Shutdown: shutdown != 0, Inputs: inputs, Next: next, Failed: list(failed)}, nil
}

// ClaimTurn claims one running owner run for continuation in this process
// (after a recovered panic in its conversation), as a restart would; nil:
// it may not continue.
func (s *Store) ClaimTurn(turn int64) (*ChatResume, error) {
	var out *ChatResume
	err := s.tx(func(tx *sql.Tx) error {
		t := Interrupted{Turn: turn}
		var role string
		if err := tx.QueryRow(`SELECT t.iface,t.chat,t.thread,t.role,t.principal,t.harness,t.reply_to,t.restart_count,(SELECT count(*) FROM inbound i WHERE i.turn_id=t.id AND i.state IN (?,?)) FROM turns t WHERE t.id=? AND t.state=?`, InRunning, InSteered, turn, TurnRunning).
			Scan(&t.Conv.Interface, &t.Conv.Chat, &t.Conv.Thread, &role, &t.Principal, &t.Harness, &t.ReplyTo, &t.Cutoffs, &t.Messages); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		t.Role = core.Role(role)
		var err error
		out, err = claimRun(tx, &t)
		return err
	})
	return out, err
}

func list(s string) []string {
	var out []string
	_ = json.Unmarshal([]byte(s), &out)
	return out
}

func listJSON(v []string) string {
	if len(v) == 0 {
		return ""
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Continue is one cutoff of a running owner run.
type Continue struct {
	Progress bool     // the cut-off attempt made durable progress
	InDoubt  []string // its tool calls in doubt, merged into the run's
	Next     string   // the engine the next attempt starts on
	Failed   []string // engines that failed in this run
}

// Continued is what ContinueTurn decided.
type Continued struct {
	Attempt int      // the next attempt's number (unchanged on GiveUp)
	Cutoffs int      // cutoffs in a row without progress, this one included
	GiveUp  bool     // RestartLimit reached: settle the turn as failed
	InDoubt []string // the run's merged tool calls in doubt
}

// maxInDoubt bounds the run's recorded tool calls in doubt.
const maxInDoubt = 20

// ContinueTurn records a cutoff of turn's attempt and starts its next
// attempt, in one transaction: the no-progress count (a clean shutdown
// counts neither way and its mark is cleared), the merged calls in doubt,
// and the next engine with the failed set. ErrStaleAttempt: the turn ended,
// a stop or reset fenced it, or another attempt owns it; nothing changed.
// GiveUp leaves the attempt as it is, for EndTurn.
func (s *Store) ContinueTurn(turn int64, attempt int, c Continue) (Continued, error) {
	var out Continued
	err := s.tx(func(tx *sql.Tx) error {
		var state, inDoubt string
		var current, noResume, shutdown, cutoffs int
		if err := tx.QueryRow(`SELECT state,attempt,no_resume,shutdown,restart_count,in_doubt FROM turns WHERE id=?`, turn).Scan(&state, &current, &noResume, &shutdown, &cutoffs, &inDoubt); err != nil {
			return err
		}
		if state != TurnRunning || current != attempt || noResume != 0 {
			return ErrStaleAttempt
		}
		switch {
		case shutdown != 0:
		case c.Progress:
			cutoffs = 0
		default:
			cutoffs++
		}
		merged := list(inDoubt)
		for _, a := range c.InDoubt {
			if !slices.Contains(merged, a) {
				merged = append(merged, a)
			}
		}
		if len(merged) > maxInDoubt {
			merged = merged[len(merged)-maxInDoubt:]
		}
		out = Continued{Attempt: attempt, Cutoffs: cutoffs, GiveUp: cutoffs >= RestartLimit, InDoubt: merged}
		if out.GiveUp {
			_, err := tx.Exec(`UPDATE turns SET restart_count=?,shutdown=0,in_doubt=? WHERE id=?`, cutoffs, listJSON(merged), turn)
			return err
		}
		out.Attempt = attempt + 1
		_, err := tx.Exec(`UPDATE turns SET attempt=?,attempt_at=?,shutdown=0,restart_count=?,in_doubt=?,next_harness=?,failed_harnesses=? WHERE id=?`,
			out.Attempt, now(), cutoffs, listJSON(merged), c.Next, listJSON(c.Failed), turn)
		return err
	})
	return out, err
}

// MarkShutdown records that every running turn was cut off by Heimdall's
// own clean shutdown, after every harness process exited: their next
// continuation does not count as a cutoff without progress.
func (s *Store) MarkShutdown() error {
	_, err := s.db.Exec(`UPDATE turns SET shutdown=1 WHERE state=?`, TurnRunning)
	return err
}

// FenceChatResume records a stop or reset: the turn is never continued,
// even if the process crashes while the native turn is still winding down.
func (s *Store) FenceChatResume(turn int64) error {
	_, err := s.db.Exec("UPDATE turns SET no_resume=1 WHERE id=? AND state=?", turn, TurnRunning)
	return err
}

// fenceCallerTurns fences the caller's running turns in conv (reset).
func fenceCallerTurns(tx *sql.Tx, conv core.ConvKey, who string) error {
	_, err := tx.Exec(`UPDATE turns SET no_resume=1 WHERE iface=? AND chat=? AND thread=? AND principal=? AND state=?`, conv.Interface, conv.Chat, conv.Thread, who, TurnRunning)
	return err
}

// fenceJobTurns fences the running turns of job's running runs: a stop,
// removal or pause is never followed by another attempt.
func fenceJobTurns(tx *sql.Tx, job string) error {
	_, err := tx.Exec(`UPDATE turns SET no_resume=1 WHERE state=? AND id IN (SELECT i.turn_id FROM job_runs r JOIN inbound i ON i.id=r.inbound_id WHERE r.job_id=? AND r.state=? AND i.turn_id IS NOT NULL)`, TurnRunning, job, RunRunning)
	return err
}

// RunInputs are a running turn's messages as a continuation needs them: the
// original ones, accepted steers and unconfirmed steers, in order.
func (s *Store) RunInputs(turn int64) ([]InboundRow, error) {
	rows, err := s.db.Query("SELECT "+inboundColumns+" FROM inbound WHERE turn_id=? AND state IN (?,?,?) ORDER BY id", turn, InRunning, InSteered, InUnconfirmed)
	if err != nil {
		return nil, err
	}
	return readInbounds(rows)
}

// RunInDoubt is the run's merged tool calls in doubt, from earlier attempts.
func (s *Store) RunInDoubt(turn int64) ([]string, error) {
	var v string
	err := s.db.QueryRow(`SELECT in_doubt FROM turns WHERE id=?`, turn).Scan(&v)
	return list(v), err
}

// SentForTurn are the texts of the turn's replies already delivered.
func (s *Store) SentForTurn(turn int64) ([]string, error) {
	rows, err := s.db.Query(`SELECT text FROM outbound WHERE state=? AND json_extract(nullif(extra,''),'$.turn_id')=? ORDER BY id`, OutSent, turn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		out = append(out, text)
	}
	return out, rows.Err()
}

// one requires exactly one changed row.
func one(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w (%d rows)", ErrStaleAttempt, n)
	}
	return nil
}
