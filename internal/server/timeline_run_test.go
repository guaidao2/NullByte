package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/agent"
	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

// stubPlanner is a deterministic Planner for handler tests.
type stubPlanner struct{ plan timeline.Plan }

func (s stubPlanner) Plan(_ context.Context, _ timeline.PlanInput) (timeline.Plan, error) {
	return s.plan, nil
}

// sequencePlanner returns one plan per call, then an empty plan. It keeps the
// unbounded run loop from planning the same assignment forever.
type sequencePlanner struct {
	plans []timeline.Plan
	calls int
}

func (s *sequencePlanner) Plan(_ context.Context, _ timeline.PlanInput) (timeline.Plan, error) {
	index := s.calls
	s.calls++
	if index >= len(s.plans) {
		return timeline.Plan{}, nil
	}
	return s.plans[index], nil
}

// stubWorker is a deterministic Worker for handler tests.
type stubWorker struct{ result timeline.WorkerResult }

func (s stubWorker) Run(_ context.Context, _ timeline.WorkerInput) (timeline.WorkerResult, error) {
	return s.result, nil
}

func TestTimelineRunInjectedPlannerAchievesGoalAndSyncsStatus(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "goal.test", Objective: "finish it"})
	if err != nil {
		t.Fatal(err)
	}
	srv.plannerFactory = func(_ store.Run, _ llm.Provider, _ string) timeline.Planner {
		return stubPlanner{plan: timeline.Plan{GoalAchieved: true, GoalSummary: "done"}}
	}
	srv.workerFactory = func(_ store.Run, _ llm.Provider, _ string, _ agent.Gate) timeline.Worker {
		return stubWorker{}
	}

	status, body := request(t, ts, http.MethodPost, "/api/runs/"+run.ID+"/timeline/run", nil)
	if status != http.StatusOK {
		t.Fatalf("timeline run: %d %s", status, body)
	}
	var payload struct {
		Plans []timeline.Plan `json:"plans"`
		Goal  timeline.Goal   `json:"goal"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Plans) != 1 || !payload.Plans[0].GoalAchieved {
		t.Fatalf("plans = %+v", payload.Plans)
	}
	if payload.Goal.Status != timeline.GoalAchieved {
		t.Fatalf("goal = %+v", payload.Goal)
	}
	got, err := st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "achieved" {
		t.Fatalf("run status = %q, want achieved", got.Status)
	}
}

func TestTimelineRunIdleRunBecomesStalled(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "work.test", Objective: "keep going"})
	if err != nil {
		t.Fatal(err)
	}
	srv.plannerFactory = func(_ store.Run, _ llm.Provider, _ string) timeline.Planner {
		return &sequencePlanner{plans: []timeline.Plan{
			{Assignments: []timeline.AssignmentDraft{{Target: "work.test", Objective: "one step"}}},
			{},
		}}
	}
	srv.workerFactory = func(_ store.Run, _ llm.Provider, _ string, _ agent.Gate) timeline.Worker {
		return stubWorker{result: timeline.WorkerResult{
			Evidence: []timeline.EvidenceDraft{{Target: "work.test", Summary: "observed", Body: "raw"}},
		}}
	}

	status, body := request(t, ts, http.MethodPost, "/api/runs/"+run.ID+"/timeline/run", nil)
	if status != http.StatusOK {
		t.Fatalf("timeline run: %d %s", status, body)
	}
	got, err := st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The goal is still open and no assignment is claimable: the run is idle,
	// not running. Recording that as stalled keeps the UI honest instead of
	// showing a phantom active run until the next restart.
	if got.Status != "stalled" {
		t.Fatalf("run status = %q, want stalled", got.Status)
	}
	tstore, err := timeline.New(st)
	if err != nil {
		t.Fatal(err)
	}
	done, _ := tstore.Assignments(context.Background(), run.ID, timeline.AssignmentDone)
	solved := 0
	for _, assignment := range done {
		if assignment.Phase != timeline.AssignmentPhaseBootstrap {
			solved++
		}
	}
	if solved != 1 {
		t.Fatalf("done assignments = %+v", done)
	}
}

func TestTimelineDefaultWorkerIsProcessWorker(t *testing.T) {
	srv, _, _ := newTestServer(t, true)
	worker, err := srv.timelineWorker(store.Run{ID: "run-process"}, nil, "", agent.AllowAll{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := worker.(*timeline.ProcessWorker); !ok {
		t.Fatalf("default worker = %T, want *timeline.ProcessWorker", worker)
	}
}

func TestTimelineReopenErrorMapping(t *testing.T) {
	_, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "reopen.test", Objective: "x"})
	if err != nil {
		t.Fatal(err)
	}

	// No timeline goal yet -> ErrNotFound -> 404.
	status, body := request(t, ts, http.MethodPost, "/api/runs/"+run.ID+"/timeline/reopen", map[string]any{"reason": "why"})
	if status != http.StatusNotFound {
		t.Fatalf("missing-goal reopen = %d %s, want 404", status, body)
	}

	tstore, err := timeline.New(st)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tstore.EnsureGoal(context.Background(), run.ID, "x", ""); err != nil {
		t.Fatal(err)
	}

	// Blank reason -> ErrInvalid -> 400.
	status, body = request(t, ts, http.MethodPost, "/api/runs/"+run.ID+"/timeline/reopen", map[string]any{"reason": "   "})
	if status != http.StatusBadRequest {
		t.Fatalf("blank reason = %d %s, want 400", status, body)
	}

	// Goal still open -> ErrConflict -> 409.
	status, body = request(t, ts, http.MethodPost, "/api/runs/"+run.ID+"/timeline/reopen", map[string]any{"reason": "real reason"})
	if status != http.StatusConflict {
		t.Fatalf("open-goal reopen = %d %s, want 409", status, body)
	}
}

func TestTimelineCancelEndpoint(t *testing.T) {
	_, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "cancel.test", Objective: "x"})
	if err != nil {
		t.Fatal(err)
	}
	tstore, err := timeline.New(st)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := tstore.EnsureGoal(ctx, run.ID, "x", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tstore.Assign(ctx, run.ID, timeline.AssignmentDraft{Target: "cancel.test", Objective: "step"}); err != nil {
		t.Fatal(err)
	}

	status, body := request(t, ts, http.MethodPost, "/api/runs/"+run.ID+"/timeline/cancel", nil)
	if status != http.StatusOK {
		t.Fatalf("cancel: %d %s", status, body)
	}
	var payload struct {
		Canceled int `json:"canceled"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Canceled != 1 {
		t.Fatalf("canceled = %d, want 1", payload.Canceled)
	}
	failed, _ := tstore.Assignments(ctx, run.ID, timeline.AssignmentFailed)
	if len(failed) != 1 {
		t.Fatalf("failed assignments = %+v", failed)
	}
}

type blockingWorker struct {
	started chan struct{}
	once    sync.Once
}

func (w *blockingWorker) Run(ctx context.Context, _ timeline.WorkerInput) (timeline.WorkerResult, error) {
	w.once.Do(func() { close(w.started) })
	<-ctx.Done()
	return timeline.WorkerResult{}, ctx.Err()
}

func TestTimelineCancelStopsActiveRun(t *testing.T) {
	srv, st, _ := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "cancel-active.test", Objective: "keep running"})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	srv.plannerFactory = func(_ store.Run, _ llm.Provider, _ string) timeline.Planner {
		return &sequencePlanner{plans: []timeline.Plan{
			{Assignments: []timeline.AssignmentDraft{{Target: "cancel-active.test", Objective: "step"}}},
			{},
		}}
	}
	srv.workerFactory = func(_ store.Run, _ llm.Provider, _ string, _ agent.Gate) timeline.Worker {
		return &blockingWorker{started: started}
	}

	runReq := httptest.NewRequest(http.MethodPost, "/api/runs/"+run.ID+"/timeline/run", nil)
	runReq.SetPathValue("id", run.ID)
	runRec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.handleTimelineRun(runRec, runReq)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start")
	}

	cancelReq := httptest.NewRequest(http.MethodPost, "/api/runs/"+run.ID+"/timeline/cancel", nil)
	cancelReq.SetPathValue("id", run.ID)
	cancelRec := httptest.NewRecorder()
	srv.handleTimelineCancel(cancelRec, cancelReq)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("active run did not stop after cancel")
	}
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", cancelRec.Code, cancelRec.Body.String())
	}
	if !strings.Contains(runRec.Body.String(), `"canceled":true`) {
		t.Fatalf("run response = %s, want canceled", runRec.Body.String())
	}
	got, err := st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "paused" {
		t.Fatalf("run status = %q, want paused", got.Status)
	}
}

type failingPlanner struct{ err error }

func (p failingPlanner) Plan(context.Context, timeline.PlanInput) (timeline.Plan, error) {
	return timeline.Plan{}, p.err
}

// A planner failure (including an unrecoverable read-window timeout) returns an
// explicit error, but the run must be paused instead of left looking active.
func TestTimelineRunPlannerFailureClosesRunState(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "fail.test", Objective: "finish it"})
	if err != nil {
		t.Fatal(err)
	}
	srv.plannerFactory = func(_ store.Run, _ llm.Provider, _ string) timeline.Planner {
		return failingPlanner{err: context.DeadlineExceeded}
	}
	srv.workerFactory = func(_ store.Run, _ llm.Provider, _ string, _ agent.Gate) timeline.Worker {
		return stubWorker{}
	}
	status, body := request(t, ts, http.MethodPost, "/api/runs/"+run.ID+"/timeline/run", nil)
	if status != http.StatusInternalServerError {
		t.Fatalf("planner failure status = %d, want 500: %s", status, body)
	}
	got, err := st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status == "active" {
		t.Fatalf("failed run is still active: %+v", got)
	}
	if got.PauseReason != store.PauseReasonError {
		t.Fatalf("pause reason = %q, want %q", got.PauseReason, store.PauseReasonError)
	}
}
