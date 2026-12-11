package timeline

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// wakePlanner records planner concurrency and returns a configurable plan.
type wakePlanner struct {
	mu        sync.Mutex
	calls     int
	active    int
	maxActive int
	sleep     time.Duration
	goalAfter int // call number at which GoalAchieved is returned; 0 disables
}

func (p *wakePlanner) Plan(_ context.Context, _ PlanInput) (Plan, error) {
	p.mu.Lock()
	p.calls++
	p.active++
	if p.active > p.maxActive {
		p.maxActive = p.active
	}
	call := p.calls
	p.mu.Unlock()
	if p.sleep > 0 {
		time.Sleep(p.sleep)
	}
	p.mu.Lock()
	p.active--
	p.mu.Unlock()
	if call == 1 {
		return Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "blocked work"}}}, nil
	}
	if p.goalAfter > 0 && call >= p.goalAfter {
		return Plan{GoalAchieved: true, GoalSummary: "done"}, nil
	}
	return Plan{}, nil
}

func (p *wakePlanner) snapshot() (calls, maxActive int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, p.maxActive
}

type blockingWorker struct {
	started  chan struct{}
	release  chan struct{}
	canceled chan struct{}
	once     sync.Once
	cancel   sync.Once
}

func newBlockingWorker() *blockingWorker {
	return &blockingWorker{
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		canceled: make(chan struct{}),
	}
}

func (w *blockingWorker) Run(ctx context.Context, _ WorkerInput) (WorkerResult, error) {
	w.once.Do(func() { close(w.started) })
	select {
	case <-w.release:
		return WorkerResult{
			Evidence: []EvidenceDraft{{Target: "t", Summary: "observed", Body: "raw"}},
			Done:     true,
		}, nil
	case <-ctx.Done():
		w.cancel.Do(func() { close(w.canceled) })
		return WorkerResult{}, ctx.Err()
	}
}

func waitForPlannerCalls(t *testing.T, planner *wakePlanner, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if calls, _ := planner.snapshot(); calls >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	calls, _ := planner.snapshot()
	t.Fatalf("planner calls = %d, want at least %d", calls, want)
}

// Wake runs the planner while the worker batch is still blocked; the worker is
// not canceled and the run only returns after the batch completes.
func TestServiceHintWakePlansBeforeBatchFinishes(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", "reproducible evidence"); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &wakePlanner{sleep: 30 * time.Millisecond}
	worker := newBlockingWorker()
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	type runResult struct {
		plans []Plan
		ran   int
		err   error
	}
	done := make(chan runResult, 1)
	go func() {
		plans, ran, err := service.Run(ctx, runID, "wake-worker")
		done <- runResult{plans: plans, ran: ran, err: err}
	}()
	select {
	case <-worker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	if calls, _ := planner.snapshot(); calls != 1 {
		t.Fatalf("planner calls before wake = %d, want 1", calls)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "human", Kind: FindingHint,
		Title: "hint", Body: "change direction", Status: StatusOpen,
	}); err != nil {
		t.Fatal(err)
	}
	service.Wake(runID)
	waitForPlannerCalls(t, planner, 2)
	// The batch is still blocked: the run must not have returned, and the
	// worker must not have been canceled.
	select {
	case result := <-done:
		t.Fatalf("run returned before the worker batch finished: %+v", result)
	default:
	}
	close(worker.release)
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("run: %v", result.err)
		}
		if len(result.plans) < 2 || result.ran != 1 {
			t.Fatalf("plans=%d ran=%d, want >=2/1", len(result.plans), result.ran)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("run did not finish after releasing the worker")
	}
}

// Run must not return while a canceled batch is still winding down: the
// worker's bookkeeping could otherwise write after runMu/runs are released.
type slowCancelWorker struct {
	started    chan struct{}
	cancelSeen chan struct{}
	once       sync.Once
}

func (w *slowCancelWorker) Run(ctx context.Context, _ WorkerInput) (WorkerResult, error) {
	w.once.Do(func() { close(w.started) })
	<-ctx.Done()
	close(w.cancelSeen)
	// Give the dispatcher a window where the batch is still in flight after
	// cancellation; Run must wait for it.
	time.Sleep(150 * time.Millisecond)
	return WorkerResult{}, ctx.Err()
}

func TestServiceCancelWaitsForBatchShutdown(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &wakePlanner{}
	worker := &slowCancelWorker{started: make(chan struct{}), cancelSeen: make(chan struct{})}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := service.Run(ctx, runID, "cancel-worker")
		done <- err
	}()
	select {
	case <-worker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	cancel()
	select {
	case <-worker.cancelSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not observe cancellation")
	}
	// Worker is still inside its shutdown window now; Run must not have
	// returned yet.
	select {
	case err := <-done:
		t.Fatalf("Run returned before the batch stopped: %v", err)
	default:
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled run returned nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after the batch stopped")
	}
}

// A pending wake is not dropped by the paused terminal check: the planner still
// runs once for the hint, then the pause is honored.
func TestServicePausedStillPlansPendingWake(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	planner := &wakePlanner{}
	worker := &fakeWorker{}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
		BatchStopped: func() bool { return true },
	}
	// Queue the wake before Run registers; registerWake reuses the channel.
	wakeCh := service.registerWake(runID)
	wakeCh <- struct{}{}
	defer service.unregisterWake(runID, wakeCh)
	plans, ran, err := service.Run(ctx, runID, "paused-worker")
	if err != nil {
		t.Fatal(err)
	}
	if calls, _ := planner.snapshot(); calls != 1 {
		t.Fatalf("planner calls = %d, want 1 for the pending hint wake", calls)
	}
	if len(plans) != 1 || ran != 0 {
		t.Fatalf("plans=%d ran=%d, want 1/0", len(plans), ran)
	}
}

// Multiple wakes queued for one planner pass are coalesced into one call.
func TestPlanOnWakeCoalescesPendingWakes(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	planner := &wakePlanner{}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
	}
	wakeCh := make(chan struct{}, 8)
	for i := 0; i < 5; i++ {
		wakeCh <- struct{}{}
	}
	plans := []Plan{}
	if _, err := service.planOnWake(ctx, runID, wakeCh, &plans); err != nil {
		t.Fatal(err)
	}
	if calls, _ := planner.snapshot(); calls != 1 {
		t.Fatalf("planner calls = %d, want exactly 1 for a coalesced burst", calls)
	}
	if calls, _ := planner.snapshot(); calls != 1 {
		t.Fatalf("planner calls = %d after drain", calls)
	}
	select {
	case <-wakeCh:
		t.Fatal("wake channel was not drained")
	default:
	}
}

func TestServiceWakeNeverRunsPlannersConcurrently(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &wakePlanner{sleep: 100 * time.Millisecond}
	worker := newBlockingWorker()
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := service.Run(ctx, runID, "wake-worker")
		done <- err
	}()
	select {
	case <-worker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	service.Wake(runID)
	waitForPlannerCalls(t, planner, 2)
	// A second burst while the wake planner is still running is coalesced into
	// the same pass; it must not start a third concurrent or duplicate planner.
	service.Wake(runID)
	time.Sleep(250 * time.Millisecond)
	if calls, maxActive := planner.snapshot(); calls < 2 || maxActive > 1 {
		t.Fatalf("planner calls=%d maxActive=%d, want >=2 and <=1", calls, maxActive)
	}
	close(worker.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("run did not finish")
	}
	if _, maxActive := planner.snapshot(); maxActive > 1 {
		t.Fatalf("planners ran concurrently: max active = %d", maxActive)
	}
}

// A wake planner that decides the goal is achieved cancels the in-flight batch
// immediately; Run still waits for the batch to unwind before returning.
func TestServiceWakeGoalCancelsBatch(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", "reproducible evidence"); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &wakePlanner{goalAfter: 2, sleep: 10 * time.Millisecond}
	worker := newBlockingWorker()
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := service.Run(ctx, runID, "goal-worker")
		done <- err
	}()
	select {
	case <-worker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	service.Wake(runID)
	waitForPlannerCalls(t, planner, 2)
	select {
	case <-worker.canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("goal achieved did not cancel the in-flight worker")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run after goal achieved: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after the canceled batch unwound")
	}
}

// An external goal achievement is detected while the batch is blocked and
// cancels it, without waiting for the worker to finish naturally.
func TestServiceExternalGoalCancelsBatch(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &wakePlanner{}
	worker := newBlockingWorker()
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := service.Run(ctx, runID, "external-goal-worker")
		done <- err
	}()
	select {
	case <-worker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	if _, err := tl.AchieveGoal(ctx, runID, "human", "done elsewhere"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-worker.canceled:
	case <-time.After(4 * time.Second):
		t.Fatal("external goal achieved did not cancel the batch")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run after external goal: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after external goal")
	}
}

// Pause is not goal completion: it stops new claims but leaves in-flight
// workers running.
func TestServicePauseCancelsInFlightWorker(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &wakePlanner{}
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
		_, _, err := service.Run(ctx, runID, "pause-worker")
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
		t.Fatal("pause did not cancel the in-flight worker")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("paused run returned an error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after pause")
	}
	goal, err := tl.Goal(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if goal.Status == GoalAchieved {
		t.Fatal("pause must not mark the goal achieved")
	}
}

type failingBlockingWorker struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *failingBlockingWorker) Run(_ context.Context, _ WorkerInput) (WorkerResult, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return WorkerResult{}, errors.New("batch boom")
}

// If the external goal and a batch error become ready together, the goal wins:
// Run returns success instead of reporting the batch failure.
func TestServiceExternalGoalWinsOverSimultaneousBatchError(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &wakePlanner{}
	worker := &failingBlockingWorker{started: make(chan struct{}), release: make(chan struct{})}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := service.Run(ctx, runID, "race-worker")
		done <- err
	}()
	select {
	case <-worker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	// Close the goal, then let the failing batch return immediately; the
	// ticker has not fired, so only the post-batch recheck can save the run.
	if _, err := tl.AchieveGoal(ctx, runID, "human", "done elsewhere"); err != nil {
		t.Fatal(err)
	}
	close(worker.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("goal achieved but run reported batch error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return")
	}
}
