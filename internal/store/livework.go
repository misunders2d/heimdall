package store

import (
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

// LiveRun is one running turn or waiting job run, as owner turns see live
// work: never message text.
type LiveRun struct {
	Turn    int64 // 0: a job run waiting to start
	Conv    core.ConvKey
	Role    core.Role
	Harness string // "" while no engine is bound
	Attempt int
	Since   time.Time
	Job     string // the job's name, for a job run
}

// LiveRuns lists running turns, then job runs waiting to start, oldest
// first, at most limit of each.
func (s *Store) LiveRuns(limit int) ([]LiveRun, error) {
	var out []LiveRun
	rows, err := s.db.Query(`SELECT t.id,t.iface,t.chat,t.thread,t.role,t.harness,t.attempt,t.started_at,
	coalesce((SELECT j.name FROM inbound i JOIN job_runs r ON r.inbound_id=i.id JOIN jobs j ON j.id=r.job_id WHERE i.turn_id=t.id LIMIT 1),'')
	FROM turns t WHERE t.state=? ORDER BY t.id LIMIT ?`, TurnRunning, limit)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r LiveRun
		var role string
		var since int64
		if err := rows.Scan(&r.Turn, &r.Conv.Interface, &r.Conv.Chat, &r.Conv.Thread, &role, &r.Harness, &r.Attempt, &since, &r.Job); err != nil {
			rows.Close()
			return nil, err
		}
		r.Role, r.Since = core.Role(role), time.UnixMilli(since)
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.db.Query(`SELECT j.name,r.due_at FROM job_runs r JOIN jobs j ON j.id=r.job_id WHERE r.state=? ORDER BY r.due_at LIMIT ?`, RunPending, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r LiveRun
		var due int64
		if err := rows.Scan(&r.Job, &due); err != nil {
			return nil, err
		}
		r.Since = time.UnixMilli(due)
		out = append(out, r)
	}
	return out, rows.Err()
}
