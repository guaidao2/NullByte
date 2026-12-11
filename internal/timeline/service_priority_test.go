package timeline

import (
	"context"
	"sync"
	"testing"
	"time"
)

type orderPlanner struct {
	mu    sync.Mutex
	order *[]string
	calls int
}

func (p *orderPlanner) Plan(_ context.Context, _ PlanInput) (Plan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	*p.order = append(*p.order, "planner")
	return Plan{GoalAchieved: true, GoalSummary: "done"}, nil
}

type orderWorker struct {
	mu    sync.Mutex
	order *[]string
	wake  func()
}

func (w *orderWorker) Run(_ context.Context, _ WorkerInput) (WorkerResult, error) {
	w.mu.Lock()
	*w.order = append(*w.order, "worker")
	w.mu.Unlock()
	if w.wake != nil {
		w.wake()
	}
	return WorkerResult{Evidence: []EvidenceDraft{{Target: "t", Summary: "observed", Body: "raw"}}}, nil
}

// With pending work and a changed finding, the batch claims the pending
// assignment before the planner is allowed to run.
func TestServiceClaimsPendingBeforePlanning(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "pending work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "human", Kind: FindingLead, Title: "finding change", Status: StatusOpen,
	}); err != nil {
		t.Fatal(err)
	}
	order := []string{}
	planner := &orderPlanner{order: &order}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
	}
	service.Workers = &WorkerService{Store: tl, Worker: &orderWorker{order: &order, wake: func() {
		service.Wake(runID)
	}}}
	if _, _, err := service.Run(ctx, runID, "w"); err != nil {
		t.Fatal(err)
	}
	if len(order) < 2 || order[0] != "worker" || order[1] != "planner" {
		t.Fatalf("order = %v, want worker then planner", order)
	}
	if planner.calls != 1 {
		t.Fatalf("planner calls = %d, want 1", planner.calls)
	}
}

type blockingPlanner struct {
	started chan struct{}
	release chan struct{}
	calls   int
}

func (p *blockingPlanner) Plan(_ context.Context, _ PlanInput) (Plan, error) {
	p.calls++
	if p.calls == 1 {
		close(p.started)
		<-p.release
	}
	return Plan{GoalAchieved: true, GoalSummary: "done"}, nil
}

// A slow planner must not prevent pending assignments from being claimed.
func TestServiceClaimsWhilePlannerIsBlocked(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "pending"}); err != nil {
		t.Fatal(err)
	}
	worker := &fakeWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "t", Summary: "observed", Body: "raw"}},
	}}
	planner := &blockingPlanner{started: make(chan struct{}), release: make(chan struct{})}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := service.Run(ctx, runID, "w")
		done <- err
	}()
	select {
	case <-planner.started:
	case <-time.After(3 * time.Second):
		t.Fatal("planner did not start")
	}
	// The planner is blocked, but the pool must already have completed the
	// pending assignment.
	deadline := time.Now().Add(3 * time.Second)
	for {
		completed, err := tl.Assignments(ctx, runID, AssignmentDone)
		if err != nil {
			t.Fatal(err)
		}
		if len(completed) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending assignment was not claimed while planner was blocked")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(planner.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("run did not finish after planner release")
	}
}

// A candidate closes claims; if the planner does not achieve the goal, the
// gate reopens and the new assignment is claimed without a new batch.
func TestServiceCandidateReopensAfterNonAchivingPlan(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &scriptedPlanner{plans: []Plan{
		{Assignments: []AssignmentDraft{{Target: "t", Objective: "first"}}},
		{Assignments: []AssignmentDraft{{Target: "t", Objective: "second"}}},
		{GoalAchieved: true, GoalSummary: "done"},
	}}
	worker := &candidateWorker{}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
		MaxWorkers:   1,
	}
	plans, ran, err := service.Run(ctx, runID, "w")
	if err != nil {
		t.Fatal(err)
	}
	if worker.calls != 2 || ran != 2 {
		t.Fatalf("worker calls=%d ran=%d, want 2/2", worker.calls, ran)
	}
	if len(plans) < 3 || !plans[len(plans)-1].GoalAchieved {
		t.Fatalf("plans = %+v", plans)
	}
}
