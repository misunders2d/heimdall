package store

// TurnIsRunning reports whether turn's attempt is still recorded as
// running: an end whose commit was reported as failed may have been
// recorded after all, and a newer attempt may own the turn.
func (s *Store) TurnIsRunning(turn int64, attempt int) (bool, error) {
	var state string
	var current int
	if err := s.db.QueryRow(`SELECT state,attempt FROM turns WHERE id=?`, turn).Scan(&state, &current); err != nil {
		return false, err
	}
	return state == TurnRunning && current == attempt, nil
}
