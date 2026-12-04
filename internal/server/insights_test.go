package server

import (
	"net/http"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
)

func TestFindingStatusAndTaskCancel(t *testing.T) {
	_, st, ts := newTestServer(t, true)
	project, err := st.EnsureDefaultProject()
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := st.CreateRun(store.Run{
		ProjectID: project.ID, Mode: "daily", Target: "example.test", Objective: "test",
	})
	if err != nil {
		t.Fatal(err)
	}

	finding, err := st.AddNode(store.Node{
		RunID: run.ID, Kind: "finding", State: "open",
		Payload: []byte(`{"title":"BOLA","severity":"high","reproducibleSteps":["step"]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, "POST", "/api/findings/"+finding.ID+"/status", map[string]any{"state": "confirmed"})
	if status != http.StatusOK {
		t.Fatalf("finding status: %d %s", status, body)
	}
	updated, err := st.GetNode(finding.ID)
	if err != nil || updated.State != "confirmed" {
		t.Fatalf("finding state = %q err=%v", updated.State, err)
	}

	task, err := st.CreateTask(store.Task{RunID: run.ID, Role: "worker", Title: "cancel me"})
	if err != nil {
		t.Fatal(err)
	}
	status, body = request(t, ts, "POST", "/api/tasks/"+task.ID+"/cancel", nil)
	if status != http.StatusOK {
		t.Fatalf("cancel task: %d %s", status, body)
	}
	cancelled, err := st.GetTask(task.ID)
	if err != nil || cancelled.Status != "cancelled" {
		t.Fatalf("task status = %q err=%v", cancelled.Status, err)
	}
}

// TestApprovalRoutesAreGone pins the removal of the approval feature: there is
// no pending-approval queue to read and no decision endpoint to call.
func TestApprovalRoutesAreGone(t *testing.T) {
	_, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Mode: "redteam", Target: "t", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/api/runs/" + run.ID + "/approvals",
		"/api/approvals",
	} {
		status, body := request(t, ts, "GET", path, nil)
		if status == http.StatusOK {
			t.Fatalf("%s still served: %d %s", path, status, body)
		}
	}
	status, body := request(t, ts, "POST", "/api/approvals/appr-x/decide", map[string]any{"approve": true})
	if status == http.StatusOK {
		t.Fatalf("decide endpoint still served: %d %s", status, body)
	}
}
