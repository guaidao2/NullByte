package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAddEvidenceRecreatesDeletedBlob(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run, _, err := st.CreateRun(Run{Target: "blob.test", Objective: "one"})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("same content")
	ev, err := st.AddEvidence(Evidence{RunID: run.ID, Label: "first"}, body)
	if err != nil {
		t.Fatal(err)
	}
	blob := filepath.Join(st.EvidenceDir, ev.RefPath)
	if err := os.Remove(blob); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddEvidence(Evidence{RunID: run.ID, Label: "second"}, body); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(blob); err != nil {
		t.Fatalf("blob not recreated after disappearing: %v", err)
	}
}

func TestDeleteProjectRemovesOnlyUnreferencedBlob(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p1, err := st.CreateProject(Project{Name: "blob project one"})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := st.CreateProject(Project{Name: "blob project two"})
	if err != nil {
		t.Fatal(err)
	}
	r1, _, err := st.CreateRun(Run{ProjectID: p1.ID, Target: "blob.test", Objective: "one"})
	if err != nil {
		t.Fatal(err)
	}
	r2, _, err := st.CreateRun(Run{ProjectID: p2.ID, Target: "blob.test", Objective: "two"})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("project shared bytes")
	ev1, err := st.AddEvidence(Evidence{RunID: r1.ID, Label: "shared"}, body)
	if err != nil {
		t.Fatal(err)
	}
	ev2, err := st.AddEvidence(Evidence{RunID: r2.ID, Label: "shared"}, body)
	if err != nil {
		t.Fatal(err)
	}
	if ev1.RefPath == "" || ev1.RefPath != ev2.RefPath {
		t.Fatalf("blob paths = %q / %q", ev1.RefPath, ev2.RefPath)
	}
	blob := filepath.Join(st.EvidenceDir, ev1.RefPath)

	if err := st.DeleteProject(p1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(blob); err != nil {
		t.Fatalf("shared blob removed while p2 still references it: %v", err)
	}
	if err := st.DeleteProject(p2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(blob); !os.IsNotExist(err) {
		t.Fatalf("orphan blob still exists: %v", err)
	}
}
