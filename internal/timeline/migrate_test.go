package timeline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
)

// A 0a run with an existing per-run directory is marked isolated, but its old
// in-workspace archive is never imported, re-encoded or deleted. The source is
// preserved byte-for-byte and marked legacy for read-only display.
func TestMigrateLegacyRunMarksSourceWithoutImporting(t *testing.T) {
	dataDir := t.TempDir()
	workspace := filepath.Join(dataDir, "workspace")
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run, _, err := st.CreateRun(store.Run{
		Target: "legacy.test", Objective: "old run", SessionArchive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetRunWorkspaceIsolated(run.ID, false); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(workspace, run.ID)
	legacyDir := filepath.Join(runDir, ".nullbyte", "sessions")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := `{"kind":"tool_call","source":"planner","tool":"shell","arguments":{"command":"id"}}` + "\n" +
		`{"kind":"tool_result","source":"planner","tool":"shell","output":"LEGACY-MARKER"}` + "\n"
	legacyPath := filepath.Join(legacyDir, "planner.jsonl")
	if err := os.WriteFile(legacyPath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	isolated, err := MigrateRunLayouts(st, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if isolated != 1 {
		t.Fatalf("isolated = %d, want 1", isolated)
	}
	loaded, err := st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.WorkspaceIsolated {
		t.Fatal("migrated run was not marked isolated")
	}
	if !loaded.LegacyArchive {
		t.Fatal("legacy archive marker was not persisted")
	}
	// The source is never removed or rewritten.
	after, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatalf("legacy source was deleted: %v", err)
	}
	if string(after) != legacy {
		t.Fatalf("legacy source was rewritten:\n%s", after)
	}
	// Nothing was imported into data/archives.
	read, err := ReadSessionArchive(SessionArchiveDir(dataDir, run.ID))
	if err != nil {
		t.Fatal(err)
	}
	if read.Verified || read.Status == "ok" || len(read.Files) != 0 {
		t.Fatalf("legacy source was imported: %+v", read)
	}
	// Read-only legacy view sees the raw file and never calls it verified.
	legacyView := ReadLegacySessionArchive(workspace, run.ID)
	if !legacyView.Present || legacyView.Verified || !legacyView.Legacy {
		t.Fatalf("legacy view = %+v", legacyView)
	}
	if len(legacyView.Files) != 1 || !strings.Contains(legacyView.Files[0].Content, "LEGACY-MARKER") {
		t.Fatalf("legacy files = %+v", legacyView.Files)
	}
}

// A run that was already isolated (e1+) is never scanned for legacy files.
func TestMigrateIgnoresNewIsolatedRun(t *testing.T) {
	dataDir := t.TempDir()
	workspace := filepath.Join(dataDir, "workspace")
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run, _, err := st.CreateRun(store.Run{Target: "new.test", Objective: "new run", SessionArchive: true})
	if err != nil {
		t.Fatal(err)
	}
	legacyDir := filepath.Join(workspace, run.ID, ".nullbyte", "sessions")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "evil.jsonl"),
		[]byte(`{"kind":"status","source":"worker","status":"EVIL"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateRunLayouts(st, workspace); err != nil {
		t.Fatal(err)
	}
	loaded, err := st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.LegacyArchive {
		t.Fatal("new isolated run was marked as legacy")
	}
	if _, err := os.Stat(filepath.Join(legacyDir, "evil.jsonl")); err != nil {
		t.Fatalf("worker file was touched: %v", err)
	}
}

func TestMigrateRunLayoutsIsIdempotent(t *testing.T) {
	dataDir := t.TempDir()
	workspace := filepath.Join(dataDir, "workspace")
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run, _, err := st.CreateRun(store.Run{Target: "t", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetRunWorkspaceIsolated(run.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, run.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	first, err := MigrateRunLayouts(st, workspace)
	if err != nil {
		t.Fatal(err)
	}
	second, err := MigrateRunLayouts(st, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if first != 1 || second != 0 {
		t.Fatalf("migration counts = %d/%d, want 1/0", first, second)
	}
}
