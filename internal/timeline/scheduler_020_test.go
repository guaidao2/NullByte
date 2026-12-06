package timeline

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type findingDuringPlanPlanner struct {
	store *Store
	runID string
}

func (p *findingDuringPlanPlanner) Plan(ctx context.Context, _ PlanInput) (Plan, error) {
	if _, err := p.store.AddFinding(ctx, Finding{
		RunID: p.runID, Actor: "planner", Kind: FindingLead,
		Title: "landed during planning", Status: StatusOpen,
	}); err != nil {
		return Plan{}, err
	}
	return Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "work"}}}, nil
}

// A finding that lands while the planner is running must stay above the
// checkpoint baseline; the plan's own assignment is in the baseline.
func TestRunPlanCheckpointUsesPrePlanSnapshot(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: &findingDuringPlanPlanner{store: tl, runID: runID}, MaxAssignments: 3},
	}
	if _, err := service.runPlan(ctx, runID); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := tl.Checkpoint(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if checkpoint.FindingCount != 0 {
		t.Fatalf("checkpoint findingCount = %d, want pre-plan 0", checkpoint.FindingCount)
	}
	if checkpoint.OpenAssignments != 1 {
		t.Fatalf("checkpoint openAssignments = %d, want the new plan's 1", checkpoint.OpenAssignments)
	}
	should, _, err := service.shouldPlan(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !should {
		t.Fatal("finding written during planning was swallowed by the checkpoint")
	}
}

// When all assignments in a batch fail, the run asks the planner for a new
// direction instead of ending immediately.
func TestServiceAllFailedBatchContinuesToPlanner(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &scriptedPlanner{plans: []Plan{
		{Assignments: []AssignmentDraft{{Target: "t", Objective: "fails"}}},
		{GoalAchieved: true, GoalSummary: "planner gave up"},
	}}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: &fakeWorker{err: errors.New("boom")}},
	}
	plans, ran, err := service.Run(ctx, runID, "w")
	if err != nil {
		t.Fatalf("one all-failed batch ended the run: %v", err)
	}
	if len(plans) != 2 || ran != 1 {
		t.Fatalf("plans=%d ran=%d, want 2/1", len(plans), ran)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventBatchFailed}})
	if err != nil || len(events) != 1 {
		t.Fatalf("batch_failed events = %+v, %v", events, err)
	}
}

func TestServiceConsecutiveBatchFailuresReachLimit(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "fails"}}}}
	service := &Service{
		Store:             tl,
		Orchestrator:      &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:           &WorkerService{Store: tl, Worker: &fakeWorker{err: errors.New("boom")}},
		BatchFailureLimit: 2,
	}
	_, _, err := service.Run(ctx, runID, "w")
	if err == nil || !strings.Contains(err.Error(), "consecutive all-failed batches") {
		t.Fatalf("err = %v, want consecutive failure limit", err)
	}
}

// A running assignment leased to another process must not end the run: the
// scheduler waits for the lease to expire and reclaims it.
func TestServiceWaitsForLeasedAssignment(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "leased"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tl.ClaimAssignment(ctx, runID, "zombie"); err != nil || !ok {
		t.Fatalf("claim = %v %v", ok, err)
	}
	claimedAt := time.Now().Add(-DefaultAssignmentLease + 500*time.Millisecond).UTC().Format(time.RFC3339Nano)
	if _, err := tl.st.DB.ExecContext(ctx,
		`UPDATE timeline_assignments SET claimed_at=? WHERE id=?`, claimedAt, assignment.ID); err != nil {
		t.Fatal(err)
	}
	planner := &scriptedPlanner{plans: []Plan{
		{}, // initial no-op plan; the pre-existing assignment is still leased
		{GoalAchieved: true, GoalSummary: "done"},
	}}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers: &WorkerService{Store: tl, Worker: &fakeWorker{result: WorkerResult{
			Evidence: []EvidenceDraft{{Target: "t", Summary: "observed", Body: "raw"}},
		}}},
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := service.Run(ctx, runID, "scheduler")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("run returned while assignment was still leased: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run after lease expiry: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not reclaim the assignment after its lease expired")
	}
	doneAssignments, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(doneAssignments) != 1 {
		t.Fatalf("done assignments = %+v, %v", doneAssignments, err)
	}
}

// A late result from a canceled worker must not write evidence/findings or
// complete the assignment.
type lateResultWorker struct {
	started chan struct{}
	release chan struct{}
}

func (w *lateResultWorker) Run(_ context.Context, _ WorkerInput) (WorkerResult, error) {
	close(w.started)
	<-w.release
	return WorkerResult{
		Evidence: []EvidenceDraft{{Target: "t", Summary: "late", Body: "late raw"}},
		Findings: []WorkerFinding{{Kind: FindingResult, Title: "late result", Target: "t"}},
		Done:     true,
	}, nil
}

func TestCanceledWorkerResultIsDiscarded(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "late"})
	if err != nil {
		t.Fatal(err)
	}
	worker := &lateResultWorker{started: make(chan struct{}), release: make(chan struct{})}
	service := &WorkerService{Store: tl, Worker: worker}
	done := make(chan struct{})
	var runErr error
	go func() {
		_, runErr = service.RunOnce(ctx, runID, "late-worker")
		close(done)
	}()
	<-worker.started
	cancel()
	close(worker.release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("RunOnce did not return")
	}
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("RunOnce error = %v, want context.Canceled", runErr)
	}
	findings, err := tl.Findings(context.Background(), runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("late result wrote findings: %+v", findings)
	}
	got, err := tl.Assignments(context.Background(), runID, "")
	if err != nil || len(got) != 1 {
		t.Fatalf("assignments = %+v, %v", got, err)
	}
	if got[0].ID != assignment.ID || got[0].Status != AssignmentFailed {
		t.Fatalf("assignment after cancel = %+v, want failed", got[0])
	}
}

// Empty worker results are failures, so a run of all-empty batches reaches the
// same consecutive-failure limit as explicit errors.
func TestServiceEmptyResultBatchesReachFailureLimit(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "empty"}}}}
	service := &Service{
		Store:             tl,
		Orchestrator:      &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:           &WorkerService{Store: tl, Worker: &fakeWorker{result: WorkerResult{}}},
		BatchFailureLimit: 2,
	}
	_, _, err := service.Run(ctx, runID, "w")
	if err == nil || !strings.Contains(err.Error(), "consecutive all-failed batches") {
		t.Fatalf("empty-result run err = %v, want failure limit", err)
	}
	events, listErr := tl.List(context.Background(), runID, Filter{Kinds: []string{EventBatchFailed}})
	if listErr != nil || len(events) != 2 {
		t.Fatalf("batch_failed events = %+v, %v; want 2", events, listErr)
	}
}
