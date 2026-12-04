package store

import "testing"

// A run delete must remove its edges through the run_id ON DELETE CASCADE.
// The legacy-edge migration used to rebuild the table without that foreign
// key, so the edge survived.
func TestDeleteRunCascadesEdges(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run, _, err := st.CreateRun(Run{Mode: "daily", Target: "example.test", Objective: "inspect"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddEdge(run.ID, "node-a", "node-b", "leads-to"); err != nil {
		t.Fatal(err)
	}
	// Delete the run row directly: this package cannot import timeline to
	// create its tables, and the assertion is about the edges foreign key.
	if _, err := st.DB.Exec(`DELETE FROM runs WHERE id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	edges, err := st.ListEdges(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(edges) != 0 {
		t.Fatalf("edges survived a run delete: %+v", edges)
	}
}

// The legacy shape has endpoint foreign keys; the migration must remove those
// while keeping run_id's cascade.
func TestMigrateEdgesKeepsRunFK(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.DB.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	// Recreate the legacy shape with the index names already attached, which is
	// what a real pre-migration database looks like.
	for _, statement := range []string{
		`DROP INDEX IF EXISTS idx_edges_run`,
		`DROP INDEX IF EXISTS uq_edges`,
		`DROP TABLE edges`,
		`CREATE TABLE edges (
		id         TEXT PRIMARY KEY,
		run_id     TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
		src_id     TEXT NOT NULL REFERENCES nodes(id),
		dst_id     TEXT NOT NULL REFERENCES nodes(id),
		rel        TEXT NOT NULL,
		created_at TEXT NOT NULL
	)`,
		`CREATE INDEX idx_edges_run ON edges(run_id)`,
		`CREATE UNIQUE INDEX uq_edges ON edges(run_id, src_id, dst_id, rel)`,
		`PRAGMA foreign_keys=ON`,
	} {
		if _, err := st.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.migrateEdges(); err != nil {
		t.Fatal(err)
	}
	rows, err := st.DB.Query(`PRAGMA foreign_key_list(edges)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var id, seq int
		var table, from, to, onUpdate, onDelete, match string
		if err := rows.Scan(&id, &seq, &table, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			t.Fatal(err)
		}
		columns[from] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !columns["run_id"] {
		t.Fatal("edges lost the run_id cascade")
	}
	if columns["src_id"] || columns["dst_id"] {
		t.Fatalf("endpoint foreign keys survived the migration: %+v", columns)
	}
	indexRows, err := st.DB.Query(`PRAGMA index_list(edges)`)
	if err != nil {
		t.Fatal(err)
	}
	defer indexRows.Close()
	indexes := map[string]bool{}
	for indexRows.Next() {
		var seq int
		var name string
		var unique, partial int
		var origin string
		if err := indexRows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			t.Fatal(err)
		}
		indexes[name] = true
	}
	if err := indexRows.Err(); err != nil {
		t.Fatal(err)
	}
	if !indexes["idx_edges_run"] || !indexes["uq_edges"] {
		t.Fatalf("migration lost the edges indexes: %+v", indexes)
	}
}
