package store

import "fmt"

// migrateEdges rebuilds the legacy edges table whose src/dst foreign keys
// pointed only at nodes. Goals live in their own table, so goal→node edges
// were silently rejected. New schemas have no FK on edge endpoints; the
// application validates both nodes and goals in AddEdge.
//
// The run_id foreign key is not a legacy marker: it is part of the current
// schema and carries the ON DELETE CASCADE that DeleteRun relies on. Only an
// endpoint FK (src_id/dst_id) triggers the rebuild, and the rebuilt table
// keeps the run_id cascade.
func (s *Store) migrateEdges() error {
	rows, err := s.DB.Query(`PRAGMA foreign_key_list(edges)`)
	if err != nil {
		return err
	}
	legacy := false
	for rows.Next() {
		var id, seq int
		var table, from, to, onUpdate, onDelete, match string
		if err := rows.Scan(&id, &seq, &table, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			rows.Close()
			return err
		}
		if from == "src_id" || from == "dst_id" {
			legacy = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if !legacy {
		return nil
	}
	if _, err := s.DB.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	defer s.DB.Exec(`PRAGMA foreign_keys=ON`)

	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	statements := []string{
		// RENAME keeps index names attached to the renamed table, so the
		// CREATE INDEX IF NOT EXISTS below would be skipped and then dropped
		// with edges_legacy. Remove them first.
		`DROP INDEX IF EXISTS idx_edges_run`,
		`DROP INDEX IF EXISTS uq_edges`,
		`ALTER TABLE edges RENAME TO edges_legacy`,
		`CREATE TABLE edges (
			id         TEXT PRIMARY KEY,
			run_id     TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
			src_id     TEXT NOT NULL,
			dst_id     TEXT NOT NULL,
			rel        TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`INSERT INTO edges (id, run_id, src_id, dst_id, rel, created_at)
		 SELECT id, run_id, src_id, dst_id, rel, created_at FROM edges_legacy`,
		`DROP TABLE edges_legacy`,
		// A legacy table whose unique index was already missing may hold
		// duplicates; collapse them before recreating the unique index.
		`DELETE FROM edges WHERE rowid NOT IN (
			SELECT MIN(rowid) FROM edges GROUP BY run_id, src_id, dst_id, rel)`,
		`CREATE INDEX IF NOT EXISTS idx_edges_run ON edges(run_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_edges ON edges(run_id, src_id, dst_id, rel)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrate edges: %w", err)
		}
	}
	return tx.Commit()
}
