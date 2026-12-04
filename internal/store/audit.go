package store

// AddAudit records one gated tool call.
func (s *Store) AddAudit(a AuditEntry) error {
	if a.ID == "" {
		a.ID = NewID("audit")
	}
	if a.CreatedAt == "" {
		a.CreatedAt = nowStr()
	}
	_, err := s.DB.Exec(`INSERT INTO audit (id, run_id, task_id, tool, action, reason, command, created_at)
		VALUES (?,?,?,?,?,?,?,?)`, a.ID, a.RunID, a.TaskID, a.Tool, a.Action, a.Reason, a.Command, a.CreatedAt)
	return err
}

// ListAudit returns the newest audit entries for a run.
func (s *Store) ListAudit(runID string, limit int) ([]AuditEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.DB.Query(`SELECT id, run_id, task_id, tool, action, reason, command, created_at
		FROM audit WHERE run_id=? ORDER BY created_at DESC LIMIT ?`, runID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var a AuditEntry
		if err := rows.Scan(&a.ID, &a.RunID, &a.TaskID, &a.Tool, &a.Action, &a.Reason, &a.Command, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
