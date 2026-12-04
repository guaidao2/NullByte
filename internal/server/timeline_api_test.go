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

func TestTimelineHintEndpoint(t *testing.T) {
	_, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, "POST", "/api/runs/"+run.ID+"/timeline/hint", map[string]any{
		"text": "优先检查 login.php 的 passwd 参数",
	})
	if status != http.StatusOK {
		t.Fatalf("hint: %d %s", status, body)
	}
	var created struct {
		Finding timeline.Finding `json:"finding"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created.Finding.Kind != timeline.FindingHint || created.Finding.Actor != "human" {
		t.Fatalf("hint finding = %+v", created.Finding)
	}
	status, body = request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline", nil)
	if status != http.StatusOK {
		t.Fatalf("timeline: %d %s", status, body)
	}
	if !strings.Contains(string(body), "优先检查 login.php 的 passwd 参数") {
		t.Fatalf("hint missing from the timeline: %s", body)
	}
	if status, _ := request(t, ts, "POST", "/api/runs/"+run.ID+"/timeline/hint", map[string]any{"text": "  "}); status != http.StatusBadRequest {
		t.Fatalf("empty hint status = %d, want 400", status)
	}
}

func TestTimelineSnapshotAndReopen(t *testing.T) {
	_, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline", nil)
	if status != http.StatusOK {
		t.Fatalf("timeline snapshot: %d %s", status, body)
	}
	var snapshot struct {
		Goal        timeline.Goal         `json:"goal"`
		Events      []timeline.Event      `json:"events"`
		Findings    []timeline.Finding    `json:"findings"`
		Assignments []timeline.Assignment `json:"assignments"`
	}
	if err := json.Unmarshal(body, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Goal.Status != timeline.GoalOpen || snapshot.Goal.Description != "get flag" {
		t.Fatalf("goal = %+v", snapshot.Goal)
	}
	tstore, err := timeline.New(st)
	if err != nil {
		t.Fatal(err)
	}
	// The snapshot GET is read-only; a run's goal is seeded when it is
	// created (handler) or by the caller.
	if _, err := timeline.EnsureGoalForRun(context.Background(), tstore, run); err != nil {
		t.Fatal(err)
	}
	if _, err := tstore.AchieveGoal(context.Background(), run.ID, "test", "flag verified"); err != nil {
		t.Fatal(err)
	}
	status, body = request(t, ts, "POST", "/api/runs/"+run.ID+"/timeline/reopen", map[string]any{
		"reason": "flag was a decoy",
	})
	if status != http.StatusOK {
		t.Fatalf("reopen: %d %s", status, body)
	}
	var reopened struct {
		Goal timeline.Goal `json:"goal"`
	}
	if err := json.Unmarshal(body, &reopened); err != nil {
		t.Fatal(err)
	}
	if reopened.Goal.Status != timeline.GoalOpen || reopened.Goal.ReopenReason != "flag was a decoy" {
		t.Fatalf("reopened goal = %+v", reopened.Goal)
	}
}
