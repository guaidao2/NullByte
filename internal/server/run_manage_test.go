package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/store"
)

func TestRunRenameExportDelete(t *testing.T) {
	_, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "example.test", Objective: "prove the result"})
	if err != nil {
		t.Fatal(err)
	}

	status, body := request(t, ts, http.MethodPatch, "/api/runs/"+run.ID, map[string]any{"title": "Renamed run"})
	if status != http.StatusOK {
		t.Fatalf("rename = %d %s", status, body)
	}
	got, err := st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Renamed run" {
		t.Fatalf("title = %q", got.Title)
	}

	status, body = request(t, ts, http.MethodGet, "/api/runs/"+run.ID+"/export", nil)
	if status != http.StatusOK {
		t.Fatalf("export = %d %s", status, body)
	}
	for _, key := range []string{`"run"`, `"goal"`, `"events"`, `"findings"`, `"assignments"`} {
		if !strings.Contains(string(body), key) {
			t.Fatalf("export missing %s: %s", key, body)
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := st.DB.Exec(`INSERT INTO events(id, run_id, kind, created_at) VALUES(?, ?, ?, ?)`,
		"evt-"+run.ID, run.ID, "tool", now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO audit(id, run_id, tool, action, created_at) VALUES(?, ?, ?, ?, ?)`,
		"audit-"+run.ID, run.ID, "shell", "run", now); err != nil {
		t.Fatal(err)
	}

	status, body = request(t, ts, http.MethodDelete, "/api/runs/"+run.ID, nil)
	if status != http.StatusOK {
		t.Fatalf("delete = %d %s", status, body)
	}
	if _, err := st.GetRun(run.ID); err == nil {
		t.Fatal("deleted run still exists")
	}
	for _, table := range []string{"events", "audit"} {
		var count int
		if err := st.DB.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE run_id=?`, run.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s rows remain after delete: %d", table, count)
		}
	}
}

func TestRunRenameRejectsEmptyTitle(t *testing.T) {
	_, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "example.test", Objective: "goal"})
	if err != nil {
		t.Fatal(err)
	}
	status, _ := request(t, ts, http.MethodPatch, "/api/runs/"+run.ID, map[string]any{"title": "  "})
	if status != http.StatusBadRequest {
		t.Fatalf("empty title = %d, want 400", status)
	}
}
