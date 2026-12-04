package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

func TestSubtimelineAPIIsSeparateFromTimelineSnapshot(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "chal.test", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tstore.AppendSubEvent(context.Background(), timeline.SubEvent{
		RunID: run.ID, AssignmentID: "asg-1", Tool: "shell",
		ArgsSummary: "id", ResultSummary: "uid=0", HasExit: true,
	}); err != nil {
		t.Fatal(err)
	}

	status, body := request(t, ts, http.MethodGet, "/api/runs/"+run.ID+"/subtimeline/asg-1?last=5", nil)
	if status != http.StatusOK {
		t.Fatalf("subtimeline: %d %s", status, body)
	}
	var payload struct {
		Events []timeline.SubEvent `json:"events"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Events) != 1 || payload.Events[0].Tool != "shell" {
		t.Fatalf("events = %+v", payload.Events)
	}

	status, body = request(t, ts, http.MethodGet, "/api/runs/"+run.ID+"/timeline", nil)
	if status != http.StatusOK {
		t.Fatalf("timeline: %d %s", status, body)
	}
	var snapshot struct {
		Events []timeline.Event `json:"events"`
	}
	if err := json.Unmarshal(body, &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, event := range snapshot.Events {
		if event.Kind == timeline.EventTool {
			t.Fatalf("subtimeline leaked into the timeline snapshot: %+v", event)
		}
	}
}

func TestPauseBatchRejectsIdleRun(t *testing.T) {
	_, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "chal.test", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, http.MethodPost, "/api/runs/"+run.ID+"/timeline/pause-batch", nil)
	if status != http.StatusConflict {
		t.Fatalf("pause idle run: %d %s", status, body)
	}
}
