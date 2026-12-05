package store

import (
	"strings"
	"testing"
)

func TestCreateRunMarksWorkspaceIsolatedAndRejectsUnsafeID(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run, _, err := st.CreateRun(Run{Target: "t", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.WorkspaceIsolated {
		t.Fatal("a new run was not marked as workspace-isolated")
	}
	// Simulate a row created before per-run isolation existed.
	if _, err := st.DB.Exec(`UPDATE runs SET workspace_isolated=0 WHERE id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	loaded, err = st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.WorkspaceIsolated {
		t.Fatal("legacy workspace marker was not persisted")
	}
	for _, id := range []string{"..", "../escape", "a/b", `a\b`, "bad\x00id"} {
		if _, _, err := st.CreateRun(Run{ID: id, Target: "t", Objective: "o"}); err == nil {
			t.Fatalf("CreateRun accepted unsafe id %q", id)
		}
	}
}

func TestCreateRunPersistsAcceptance(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run, _, err := st.CreateRun(Run{Target: "t", Objective: "objective", Acceptance: "custom acceptance"})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Acceptance != "custom acceptance" {
		t.Fatalf("acceptance = %q", loaded.Acceptance)
	}
}

func TestRunIDValidationRejectsControlCharacters(t *testing.T) {
	for _, id := range []string{"", " ", ".", "..", "a/b", `a\b`, "bad\nid"} {
		if err := validateRunID(id); err == nil {
			t.Fatalf("validateRunID(%q) unexpectedly succeeded", id)
		}
	}
	if err := validateRunID("run-0123456789ab"); err != nil {
		t.Fatalf("valid id rejected: %v", err)
	}
	if strings.TrimSpace("run-ok") != "run-ok" {
		t.Fatal("sanity")
	}
}
