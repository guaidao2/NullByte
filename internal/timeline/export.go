package timeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ArchiveManifestKey is the timeline_meta key holding the DB copy of a run's
// archive manifest.
func ArchiveManifestKey(runID string) string { return "archive_manifest:" + runID }

// SaveArchiveManifest stores the DB copy of the archive manifest. The file
// manifest remains authoritative for writes; this copy preserves what should
// exist even if the archive directory is deleted/truncated.
func (s *Store) SaveArchiveManifest(runID string, manifest ArchiveManifest) error {
	runID = clean(runID)
	if runID == "" {
		return ErrInvalid
	}
	manifest.RunID = runID
	manifest.UpdatedAt = now()
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	_, err = s.st.DB.ExecContext(context.Background(),
		`INSERT INTO timeline_meta(key, value) VALUES(?, ?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, ArchiveManifestKey(runID), string(raw))
	return err
}

// ArchiveManifest reads the DB copy of the run's archive manifest.
func (s *Store) ArchiveManifest(runID string) (ArchiveManifest, bool, error) {
	runID = clean(runID)
	if runID == "" {
		return ArchiveManifest{}, false, ErrInvalid
	}
	var raw string
	err := s.st.DB.QueryRowContext(context.Background(),
		`SELECT value FROM timeline_meta WHERE key=?`, ArchiveManifestKey(runID)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ArchiveManifest{}, false, nil
	}
	if err != nil {
		return ArchiveManifest{}, false, err
	}
	var manifest ArchiveManifest
	if err := json.Unmarshal([]byte(raw), &manifest); err != nil {
		return ArchiveManifest{}, false, fmt.Errorf("timeline: decode DB archive manifest: %w", err)
	}
	return manifest, true, nil
}

// TeamDelivery is one delivery receipt from the team-ops transcript. It is
// exported for forensic completeness; it feeds the latency metric only.
type TeamDelivery struct {
	RunID        string `json:"runId"`
	AssignmentID string `json:"assignmentId"`
	MessageID    string `json:"messageId"`
	DeliveredAt  string `json:"deliveredAt"`
}

// ExportSubEvents returns one run's full retained subtimeline, including rows
// marked private. The ordinary worker-facing read path keeps private rows out;
// a full forensic export deliberately includes them, matching its inclusion of
// private chat and private evidence. Rows are ordered by assignment and then
// seq so a reader can replay each worker console.
func (s *Store) ExportSubEvents(ctx context.Context, runID string, limit int) ([]SubEvent, bool, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, false, ErrInvalid
	}
	if limit <= 0 || limit > 100_000 {
		limit = 50_000
	}
	rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, assignment_id, ts, tool,
		args_summary, result_summary, exit_code, has_exit, stdout_bytes, stderr_bytes,
		duration_ms, raw_sha256, error, private
		FROM timeline_sub_events WHERE run_id=? ORDER BY assignment_id, seq LIMIT ?`,
		runID, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	events := []SubEvent{}
	for rows.Next() {
		var event SubEvent
		var hasExit, private int
		if err := rows.Scan(&event.ID, &event.RunID, &event.AssignmentID, &event.TS, &event.Tool,
			&event.ArgsSummary, &event.ResultSummary, &event.ExitCode, &hasExit,
			&event.StdoutBytes, &event.StderrBytes, &event.DurationMS, &event.RawSHA256, &event.Error,
			&private); err != nil {
			return nil, false, err
		}
		event.HasExit = hasExit != 0
		event.Private = private != 0
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(events) > limit
	if truncated {
		events = events[:limit]
	}
	return events, truncated, nil
}

// Deliveries returns every team delivery receipt for a run.
func (s *Store) Deliveries(ctx context.Context, runID string) ([]TeamDelivery, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, ErrInvalid
	}
	rows, err := s.st.DB.QueryContext(ctx,
		`SELECT run_id, assignment_id, message_id, delivered_at
		FROM timeline_team_deliveries WHERE run_id=? ORDER BY seq`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TeamDelivery{}
	for rows.Next() {
		var d TeamDelivery
		if err := rows.Scan(&d.RunID, &d.AssignmentID, &d.MessageID, &d.DeliveredAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RunMeta returns this run's timeline_meta entries (currently the genesis
// anchor). The global migration marker is not run data and is omitted.
func (s *Store) RunMeta(ctx context.Context, runID string) (map[string]string, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, ErrInvalid
	}
	out := map[string]string{}
	rows, err := s.st.DB.QueryContext(ctx,
		`SELECT key, value FROM timeline_meta WHERE key=?`, genesisKey(runID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, rows.Err()
}

// BriefOrEmpty returns the handover brief, or a zero value when none exists.
func (s *Store) BriefOrEmpty(ctx context.Context, runID string) (Brief, error) {
	brief, err := s.Brief(ctx, runID)
	if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return Brief{}, nil
	}
	if err != nil {
		return Brief{}, fmt.Errorf("timeline: read brief: %w", err)
	}
	return brief, nil
}

// CheckpointOrEmpty returns the last planner snapshot, or a zero value.
func (s *Store) CheckpointOrEmpty(ctx context.Context, runID string) (Checkpoint, error) {
	cp, err := s.Checkpoint(ctx, runID)
	if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return Checkpoint{}, nil
	}
	if err != nil {
		return Checkpoint{}, fmt.Errorf("timeline: read checkpoint: %w", err)
	}
	return cp, nil
}
