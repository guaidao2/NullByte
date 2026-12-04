package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

// The production snapshot path must actually verify the hash chain. Before the
// fix VerifyHashChain only ran in tests; a tampered run loaded normally.
func TestTimelineSnapshotReportsHashMismatch(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{
		Mode: "ctf", Target: "http://chal", Objective: "get flag",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Seed the run's origin exactly like the server's creation path does, so a
	// genesis anchor exists to verify.
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := timeline.EnsureGoalForRun(context.Background(), tstore, run); err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline", nil)
	if status != http.StatusOK {
		t.Fatalf("timeline snapshot: %d %s", status, body)
	}
	var snapshot struct {
		HashMismatch bool   `json:"hashMismatch"`
		HashError    string `json:"hashError"`
	}
	if err := json.Unmarshal(body, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.HashMismatch {
		t.Fatalf("fresh run reported hash mismatch: %s", snapshot.HashError)
	}

	// Tamper with the first event after the fact. The stored hash no longer
	// matches, so every load path must surface the mismatch instead of a 500.
	if _, err := st.DB.Exec(`UPDATE timeline_events SET body=? WHERE run_id=? AND kind=?`,
		"scope: EVIL", run.ID, "run_started"); err != nil {
		t.Fatal(err)
	}
	status, body = request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline", nil)
	if status != http.StatusOK {
		t.Fatalf("tampered snapshot must stay readable, got %d %s", status, body)
	}
	snapshot = struct {
		HashMismatch bool   `json:"hashMismatch"`
		HashError    string `json:"hashError"`
	}{}
	if err := json.Unmarshal(body, &snapshot); err != nil {
		t.Fatal(err)
	}
	if !snapshot.HashMismatch {
		t.Fatalf("tampered timeline was not reported as hash_mismatch: %s", body)
	}
	if !strings.Contains(snapshot.HashError, "hash") && !strings.Contains(snapshot.HashError, "genesis") {
		t.Fatalf("hashError does not explain the mismatch: %q", snapshot.HashError)
	}
}
