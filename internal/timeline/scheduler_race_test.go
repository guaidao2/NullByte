package timeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A reclaimed assignment gets a new worker and a new registration token. The
// old worker's deferred unregister must not delete the live registration, or a
// planner cancel would only change the store row and never stop the worker.
func TestUnregisterRunningKeepsNewerRegistration(t *testing.T) {
	service := &WorkerService{}
	var oldCanceled, newCanceled atomic.Bool
	oldToken := service.registerRunning("assign-1", func() { oldCanceled.Store(true) })
	newToken := service.registerRunning("assign-1", func() { newCanceled.Store(true) })
	service.unregisterRunning("assign-1", oldToken)
	service.CancelAssignment("assign-1")
	if !newCanceled.Load() {
		t.Fatal("the current registration was lost by the stale unregister")
	}
	if oldCanceled.Load() {
		t.Fatal("the stale registration was canceled instead of the live one")
	}
	service.unregisterRunning("assign-1", newToken)
	service.CancelAssignment("assign-1")
	if oldCanceled.Load() {
		t.Fatal("cancel after unregister reached the stale worker")
	}
}

// A planner cancel can land between ClaimAssignment and registerRunning. The
// tombstone must be consumed by the registration so the worker never starts.
func TestCancelBeforeRegisterIsHonored(t *testing.T) {
	service := &WorkerService{}
	service.CancelAssignment("assign-window")
	var canceled atomic.Bool
	token := service.registerRunning("assign-window", func() { canceled.Store(true) })
	if !canceled.Load() {
		t.Fatal("a cancel issued before registration was dropped")
	}
	service.unregisterRunning("assign-window", token)
}

// The registry re-reads the store status after registering. A cancel that only
// updated the store (no registry entry yet) still stops the worker before it
// runs and before it can write evidence.
func TestRunOnceStopsWhenCanceledBetweenClaimAndRegister(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "cancel me"})
	if err != nil {
		t.Fatal(err)
	}
	worker := &fakeWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "t", Summary: "should not land", Body: "raw"}},
	}}
	service := &WorkerService{Store: tl, Worker: worker}
	service.afterClaim = func(claimed Assignment) {
		if claimed.ID != assignment.ID {
			t.Fatalf("afterClaim id = %q, want %q", claimed.ID, assignment.ID)
		}
		// Only the store changes here: the registry is intentionally untouched
		// so this exercises the post-register status re-check.
		if err := tl.CancelAssignment(ctx, runID, assignment.ID, "planner canceled"); err != nil {
			t.Fatalf("cancel during claim window: %v", err)
		}
	}
	ran, err := service.RunOnce(ctx, runID, "w")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !ran {
		t.Fatal("expected the assignment to stay claimed (then canceled)")
	}
	if worker.calls != 0 {
		t.Fatalf("worker ran after the cancel: %d call(s)", worker.calls)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 0 {
		t.Fatalf("findings = %+v, %v; canceled worker must not write evidence", findings, err)
	}
	canceled, err := tl.Assignments(ctx, runID, AssignmentCanceled)
	if err != nil || len(canceled) != 1 || canceled[0].ID != assignment.ID {
		t.Fatalf("canceled = %+v, %v", canceled, err)
	}
}

// A claim must never be handed out after the goal is achieved, even if the
// scheduler has not noticed yet.
func TestClaimAssignmentRefusesAchievedGoal(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "too late"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AchieveGoal(ctx, runID, "human", "done elsewhere"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tl.ClaimAssignment(ctx, runID, "w"); err != nil || ok {
		t.Fatalf("claim after goal achieved = %v, %v; want no claim", ok, err)
	}
	pending, err := tl.Assignments(ctx, runID, AssignmentPending)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, %v; want the assignment left pending", pending, err)
	}
}

// A slow, successfully running assignment must not be canceled by the failure
// limit while sibling slots fail quickly. Only an epoch with no success at all
// counts toward the limit.
type epochWorker struct {
	mu          sync.Mutex
	calls       int
	slowStarted chan struct{}
	releaseSlow chan struct{}
	once        sync.Once
}

func (w *epochWorker) Run(ctx context.Context, input WorkerInput) (WorkerResult, error) {
	w.mu.Lock()
	w.calls++
	w.mu.Unlock()
	if strings.Contains(input.Assignment.Objective, "slow") {
		w.once.Do(func() { close(w.slowStarted) })
		select {
		case <-w.releaseSlow:
			return WorkerResult{
				Evidence: []EvidenceDraft{{Target: "t", Summary: "slow success", Body: "raw"}},
			}, nil
		case <-ctx.Done():
			return WorkerResult{}, ctx.Err()
		}
	}
	return WorkerResult{}, errors.New("boom")
}

type epochPlanner struct {
	mu        sync.Mutex
	calls     int
	succeeded atomic.Bool
}

func (p *epochPlanner) Plan(context.Context, PlanInput) (Plan, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	if call == 1 {
		return Plan{Assignments: []AssignmentDraft{
			{Target: "t", Objective: "slow success work"},
			{Target: "t", Objective: "fail-1"},
		}}, nil
	}
	if p.succeeded.Load() {
		return Plan{GoalAchieved: true, GoalSummary: "done"}, nil
	}
	return Plan{Assignments: []AssignmentDraft{{
		Target: "t", Objective: fmt.Sprintf("fail-%d", call),
	}}}, nil
}

func TestPoolFailureLimitIgnoresInFlightSuccess(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	worker := &epochWorker{slowStarted: make(chan struct{}), releaseSlow: make(chan struct{})}
	planner := &epochPlanner{}
	service := &Service{
		Store:             tl,
		Orchestrator:      &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:           &WorkerService{Store: tl, Worker: worker},
		MaxWorkers:        2,
		BatchFailureLimit: 2,
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := service.Run(ctx, runID, "w")
		done <- err
	}()
	select {
	case <-worker.slowStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("slow assignment never started")
	}
	// While the slow assignment is still running, let other slots fail several
	// times. The old per-error accounting would cancel the whole pool here.
	deadline := time.Now().Add(3 * time.Second)
	for {
		failed, err := tl.Assignments(ctx, runID, AssignmentFailed)
		if err != nil {
			t.Fatal(err)
		}
		if len(failed) >= 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d failed attempts while the slow one ran", len(failed))
		}
		time.Sleep(10 * time.Millisecond)
	}
	planner.succeeded.Store(true)
	close(worker.releaseSlow)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("failure limit fired while a healthy assignment was in flight: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not finish after the slow assignment succeeded")
	}
	doneAssignments, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(doneAssignments) != 1 {
		t.Fatalf("done = %+v, %v; want the slow assignment completed", doneAssignments, err)
	}
}

// A terminal decision must not report success when the pool refuses to unwind:
// the stuck worker could still write after Run returned.
type stubbornWorker struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *stubbornWorker) Run(context.Context, WorkerInput) (WorkerResult, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return WorkerResult{Evidence: []EvidenceDraft{{Target: "t", Summary: "late", Body: "late"}}}, nil
}

func TestPoolReportsStuckWorkerInsteadOfSilentSuccess(t *testing.T) {
	oldGrace := poolStopGrace
	poolStopGrace = 100 * time.Millisecond
	defer func() { poolStopGrace = oldGrace }()

	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "stuck"}}}}
	worker := &stubbornWorker{started: make(chan struct{}), release: make(chan struct{})}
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
	case <-worker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	if _, err := tl.AchieveGoal(ctx, runID, "human", "done outside"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Run reported success while the worker ignored cancellation")
		}
		if !strings.Contains(err.Error(), "did not stop") {
			t.Fatalf("err = %v, want a pool-stop error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the stop grace")
	}
	close(worker.release)
	// The eventually finished stale worker must not resurrect a canceled
	// assignment as running.
	time.Sleep(50 * time.Millisecond)
	running, err := tl.Assignments(ctx, runID, AssignmentRunning)
	if err != nil || len(running) != 0 {
		t.Fatalf("running = %+v, %v; want leases released", running, err)
	}
}

// A candidate that lands while the planner is running must keep claims closed
// until the next planner pass consumes it.
type candidateDuringPlanPlanner struct {
	store        *Store
	runID        string
	mu           sync.Mutex
	calls        int
	thirdStarted chan struct{}
	releaseThird chan struct{}
	thirdOnce    sync.Once
}

func (p *candidateDuringPlanPlanner) Plan(ctx context.Context, _ PlanInput) (Plan, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	switch call {
	case 1:
		return Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "first"}}}, nil
	case 2:
		// The candidate arrives after the planner snapshot was taken.
		if _, _, err := p.store.AppendGoalCandidateIfNew(ctx, Event{
			RunID: p.runID, Actor: "test", Kind: EventGoalCandidate,
			Summary: "late candidate", Body: "late candidate",
		}); err != nil {
			return Plan{}, err
		}
		return Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "second"}}}, nil
	default:
		p.thirdOnce.Do(func() { close(p.thirdStarted) })
		<-p.releaseThird
		return Plan{GoalAchieved: true, GoalSummary: "done"}, nil
	}
}

func TestCandidateDuringPlanKeepsClaimsClosed(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &candidateDuringPlanPlanner{
		store: tl, runID: runID,
		thirdStarted: make(chan struct{}), releaseThird: make(chan struct{}),
	}
	worker := &fakeWorker{result: WorkerResult{
		Findings: []WorkerFinding{{Kind: FindingResult, Title: "result", Target: "t"}},
	}}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
		MaxWorkers:   1,
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := service.Run(ctx, runID, "w")
		done <- err
	}()
	select {
	case <-planner.thirdStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("planner did not reach the third pass")
	}
	// The late candidate is not handled by the second plan. If claims reopened
	// here, the pool would claim "second" while the third planner is blocked.
	time.Sleep(200 * time.Millisecond)
	if worker.calls != 1 {
		t.Fatalf("worker calls = %d, want only the first assignment", worker.calls)
	}
	close(planner.releaseThird)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not finish")
	}
}

// Teardown cancellation must not leave a fake batch_failed event behind.
func TestPoolShutdownCancellationDoesNotWriteBatchFailed(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "pause work"}}}}
	worker := newBlockingWorker()
	var paused atomic.Bool
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
		BatchStopped: paused.Load,
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := service.Run(ctx, runID, "w")
		done <- err
	}()
	select {
	case <-worker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	paused.Store(true)
	select {
	case <-worker.canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("pause did not cancel the worker")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("paused run: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("run did not return after pause")
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventBatchFailed}})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("batch_failed events after pause = %+v, want none", events)
	}
}
