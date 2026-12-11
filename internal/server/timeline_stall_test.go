package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/agent"
	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

// crashingWorker fails every assignment as infrastructure, leaving no fact.
type crashingWorker struct{}

func (crashingWorker) Run(context.Context, timeline.WorkerInput) (timeline.WorkerResult, error) {
	return timeline.WorkerResult{}, fmt.Errorf("%w: crash", timeline.ErrWorkerProcess)
}

// A no-progress run must report the stall to the commander instead of stopping
// itself. The run keeps going until an external cancel, so this test cancels it
// and then checks that the report exists and the run was not auto-marked
// stalled with a "brake stopped it" reason.
func TestTimelineRunReportsStallWithoutAutoStop(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "stall.test", Objective: "keep going"})
	if err != nil {
		t.Fatal(err)
	}
	srv.plannerFactory = func(_ store.Run, _ llm.Provider, _ string) timeline.Planner {
		return stubPlanner{plan: timeline.Plan{Assignments: []timeline.AssignmentDraft{{
			Target: "stall.test", Objective: "probe",
		}}}}
	}
	srv.workerFactory = func(_ store.Run, _ llm.Provider, _ string, _ agent.Gate) timeline.Worker {
		return crashingWorker{}
	}
	tstore, err := timeline.New(st)
	if err != nil {
		t.Fatal(err)
	}

	type runResult struct {
		status int
		body   []byte
		err    error
	}
	done := make(chan runResult, 1)
	go func() {
		resp, err := http.Post(ts.URL+"/api/runs/"+run.ID+"/timeline/run", "application/json", nil)
		if err != nil {
			done <- runResult{err: err}
			return
		}
		defer resp.Body.Close()
		body := make([]byte, 0, 4096)
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			body = append(body, buf[:n]...)
			if err != nil {
				break
			}
		}
		done <- runResult{status: resp.StatusCode, body: body}
	}()

	// Wait for the scheduler's stalled report, then cancel externally.
	deadline := time.Now().Add(20 * time.Second)
	reported := false
	for time.Now().Before(deadline) {
		messages, merr := tstore.Messages(context.Background(), run.ID, timeline.MessageFilter{Kinds: []string{timeline.TeamPostStalled}})
		if merr == nil && len(messages) > 0 {
			reported = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !reported {
		t.Fatal("expected a stalled report while the run kept running")
	}
	if status, body := request(t, ts, http.MethodPost, "/api/runs/"+run.ID+"/timeline/cancel", nil); status != http.StatusOK {
		t.Fatalf("cancel: %d %s", status, body)
	}
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("timeline run: %v", result.err)
		}
		if result.status != http.StatusOK || !strings.Contains(string(result.body), "canceled") {
			t.Fatalf("timeline run ended as %d %s, want an external cancel", result.status, result.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not stop after an external cancel")
	}
	messages, err := tstore.Messages(context.Background(), run.ID, timeline.MessageFilter{Kinds: []string{timeline.TeamPostStalled}})
	if err != nil || len(messages) == 0 {
		t.Fatalf("stalled report = %+v, %v", messages, err)
	}
	if !strings.Contains(strings.ToLower(messages[0].Text), "not terminated") {
		t.Fatalf("stalled report must not claim a termination: %q", messages[0].Text)
	}
	events, err := tstore.List(context.Background(), run.ID, timeline.Filter{Kinds: []string{timeline.EventRunStalled}})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("the stall must not be recorded as an automatic run stop: %+v", events)
	}
}
