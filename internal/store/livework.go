package store

// LiveJob is one job run running or waiting to start, as owner turns see
// live work: never message text.
type LiveJob struct {
	Run     int64
	Name    string
	Running bool
}

// LiveJobs lists every job run running or waiting to start, watch checks
// included, oldest due first.
func (s *Store) LiveJobs() ([]LiveJob, error) {
	rows, err := s.db.Query(`SELECT r.id,j.name,r.state=? FROM job_runs r JOIN jobs j ON j.id=r.job_id WHERE r.state IN (?,?) ORDER BY r.due_at,r.id`, RunRunning, RunRunning, RunPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LiveJob
	for rows.Next() {
		var j LiveJob
		if err := rows.Scan(&j.Run, &j.Name, &j.Running); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
