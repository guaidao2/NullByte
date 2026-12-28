package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// RenameRun changes only the display title; target, scope and timeline are
// untouched.
func (s *Store) RenameRun(id, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return fmt.Errorf("title required")
	}
	res, err := s.DB.Exec(`UPDATE runs SET title=?, updated_at=? WHERE id=?`, title, nowStr(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// DeleteRun removes one run and every run-scoped record, including the
// timeline tables which have no foreign key back to runs.
func (s *Store) DeleteRun(id string) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	blobPaths, err := s.evidenceBlobPaths(tx,
		`SELECT DISTINCT ref_path FROM evidence WHERE run_id=? AND ref_path<>''`, id)
	if err != nil {
		return fmt.Errorf("collect run evidence: %w", err)
	}

	for _, query := range []string{
		`DELETE FROM events WHERE run_id=?`,
		`DELETE FROM audit WHERE run_id=?`,
		`DELETE FROM evidence WHERE run_id=?`,
	} {
		if _, err := tx.Exec(query, id); err != nil {
			return fmt.Errorf("delete run timeline: %w", err)
		}
	}
	if err := deleteTimelineRows(tx, `run_id=?`, `id=?`, id); err != nil {
		return err
	}
	// The run's genesis anchor is keyed by run ID in timeline_meta; a deleted
	// run must not leave it behind (a reused/imported run ID would inherit the
	// stale anchor and fail verification).
	if err := deleteGenesisAnchors(tx, `id=?`, id); err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM runs WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	orphans, err := s.unreferencedBlobPaths(tx, blobPaths)
	if err != nil {
		return fmt.Errorf("check run evidence refs: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.removeBlobFiles(orphans)
	return nil
}
