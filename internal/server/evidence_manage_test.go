package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
)

func TestDeleteRunKeepsSharedEvidenceBlob(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	if _, err := srv.timelineStore(); err != nil {
		t.Fatal(err)
	}
	run1, _, err := st.CreateRun(store.Run{Target: "shared.test", Objective: "one"})
	if err != nil {
		t.Fatal(err)
	}
	run2, _, err := st.CreateRun(store.Run{Target: "shared.test", Objective: "two"})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("identical evidence bytes")
	ev1, err := st.AddEvidence(store.Evidence{RunID: run1.ID, Label: "shared"}, body)
	if err != nil {
		t.Fatal(err)
	}
	ev2, err := st.AddEvidence(store.Evidence{RunID: run2.ID, Label: "shared"}, body)
	if err != nil {
		t.Fatal(err)
	}
	if ev1.RefPath == "" || ev1.RefPath != ev2.RefPath {
		t.Fatalf("blob paths = %q / %q", ev1.RefPath, ev2.RefPath)
	}
	blob := filepath.Join(st.EvidenceDir, ev1.RefPath)

	status, resp := request(t, ts, http.MethodDelete, "/api/runs/"+run1.ID, nil)
	if status != http.StatusOK {
		t.Fatalf("delete run1 = %d %s", status, resp)
	}
	if _, err := os.Stat(blob); err != nil {
		t.Fatalf("shared blob removed while still referenced: %v", err)
	}

	status, resp = request(t, ts, http.MethodDelete, "/api/runs/"+run2.ID, nil)
	if status != http.StatusOK {
		t.Fatalf("delete run2 = %d %s", status, resp)
	}
	if _, err := os.Stat(blob); !os.IsNotExist(err) {
		t.Fatalf("orphan blob still exists: %v", err)
	}
}
