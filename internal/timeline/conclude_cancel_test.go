package timeline

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// blockingConcludeWorker fails or returns nothing so RunOnce enters Conclude,
// then blocks until the conclusion context is canceled. The result it returns
// looks applicable: a canceled run must not write it.
type blockingConcludeWorker struct {
	fail             bool
	runStarted       chan struct{}
	concludeStarted  chan struct{}
	concludeCanceled chan struct{}
	runOnce          sync.Once
	concludeOnce     sync.Once
	cancelOnce       sync.Once
}

func newBlockingConcludeWorker(fail bool) *blockingConcludeWorker {
	return &blockingConcludeWorker{
		fail:             fail,
		runStarted:       make(chan struct{}),
		concludeStarted:  make(chan struct{}),
		concludeCanceled: make(chan struct{}),
	}
}

func (w *blockingConcludeWorker) Run(context.Context, WorkerInput) (WorkerResult, error) {
	w.runOnce.Do(func() { close(w.runStarted) })
	if w.fail {
		return WorkerResult{}, errors.New("worker run failed")
	}
	return WorkerResult{}, nil
}

func (w *blockingConcludeWorker) Conclude(ctx context.Context, _ WorkerInput, _ string) (WorkerResult, error) {
	w.concludeOnce.Do(func() { close(w.concludeStarted) })
	<-ctx.Done()
	w.cancelOnce.Do(func() { close(w.concludeCanceled) })
	return WorkerResult{
		Findings: []WorkerFinding{{Kind: FindingAsset, Title: "late conclusion", Target: "t"}},
		Note:     "late conclusion",
	}, nil
}

// A terminal transition (goal/pause/cancel) that lands while a slot is in
// Conclude must cancel the conclusion and let Run finish inside the pool-stop
// grace, not after the full ConcludeTimeout. The canceled conclusion must not
// be applied and the assignment must not be released back to pending.
func TestConcludeStopsOnTerminalTransition(t *testing.T) {
	cases := []struct {
		name     string
		wantErr  bool
		terminal func(t *testing.T, ctx context.Context, cancel context.CancelFunc, tl *Store, runID string, paused *atomic.Bool)
	}{
		{
			name: "goal achieved",
			terminal: func(t *testing.T, ctx context.Context, _ context.CancelFunc, tl *Store, runID string, _ *atomic.Bool) {
				t.Helper()
				if _, err := tl.AchieveGoal(ctx, runID, "human", "done outside"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "pause",
			terminal: func(t *testing.T, _ context.Context, _ context.CancelFunc, _ *Store, _ string, paused *atomic.Bool) {
				t.Helper()
				paused.Store(true)
			},
		},
		{
			name:    "run canceled",
			wantErr: true,
			terminal: func(_ *testing.T, _ context.Context, cancel context.CancelFunc, _ *Store, _ string, _ *atomic.Bool) {
				cancel()
			},
		},
	}
	for _, fail := range []bool{true, false} {
		for _, tc := range cases {
			name := tc.name
			if fail {
				name += "/run error"
			} else {
				name += "/empty result"
			}
			t.Run(name, func(t *testing.T) {
				tl, runID := newTimeline(t)
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
					t.Fatal(err)
				}
				markBootstrapDone(t, tl, runID)
				worker := newBlockingConcludeWorker(fail)
				var paused atomic.Bool
				service := &Service{
					Store:        tl,
					Orchestrator: &Orchestrator{Store: tl, Planner: &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "conclude"}}}}, MaxAssignments: 3},
					Workers:      &WorkerService{Store: tl, Worker: worker},
					BatchStopped: paused.Load,
				}
				done := make(chan error, 1)
				go func() {
					_, _, err := service.Run(ctx, runID, "w")
					done <- err
				}()
				select {
				case <-worker.concludeStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("worker never reached Conclude")
				}
				tc.terminal(t, ctx, cancel, tl, runID, &paused)
				select {
				case err := <-done:
					if tc.wantErr && err == nil {
						t.Fatal("canceled run returned nil")
					}
					if !tc.wantErr && err != nil {
						t.Fatalf("run returned an error instead of stopping cleanly: %v", err)
					}
				case <-time.After(4 * time.Second):
					t.Fatal("Run waited for Conclude instead of canceling it")
				}
				select {
				case <-worker.concludeCanceled:
				case <-time.After(2 * time.Second):
					t.Fatal("Conclude context was not canceled")
				}
				// The run context may be canceled here; settle reads use a fresh
				// context so the test observes the final assignment/finding state.
				checkCtx := context.Background()
				for _, status := range []string{AssignmentPending, AssignmentRunning} {
					open, err := tl.Assignments(checkCtx, runID, status)
					if err != nil {
						t.Fatal(err)
					}
					if len(open) != 0 {
						t.Fatalf("%s assignments = %+v; canceled conclusion must settle the claim", status, open)
					}
				}
				findings, err := tl.Findings(checkCtx, runID, 0)
				if err != nil {
					t.Fatal(err)
				}
				if len(findings) != 0 {
					t.Fatalf("findings = %+v; a canceled conclusion must not be applied", findings)
				}
			})
		}
	}
}

type wakeThenWorkPlanner struct {
	mu    sync.Mutex
	calls int
}

func (p *wakeThenWorkPlanner) Plan(context.Context, PlanInput) (Plan, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	switch call {
	case 1:
		return Plan{}, nil
	case 2:
		return Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "work after wake"}}}, nil
	default:
		return Plan{GoalAchieved: true, GoalSummary: "done"}, nil
	}
}

// The terminal check may close the claim gate and then reopen it because a wake
// arrived. Slots must wait through that window instead of retiring, or pending
// work created by the wake's plan would never be claimed.
func TestClaimGateReopenKeepsSlotsAlive(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &wakeThenWorkPlanner{}
	worker := &fakeWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "t", Summary: "observed", Body: "raw"}},
	}}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
		MaxWorkers:   1,
	}
	var hookOnce sync.Once
	service.onClaimGateClosed = func() {
		hookOnce.Do(func() {
			service.Wake(runID)
			// Longer than the slot's idle poll, so a slot that retires on a
			// closed gate has definitely observed it.
			time.Sleep(250 * time.Millisecond)
		})
	}
	plans, ran, err := service.Run(ctx, runID, "w")
	if err != nil {
		t.Fatalf("run did not recover after the gate reopened: %v (plans=%d ran=%d)", err, len(plans), ran)
	}
	if ran != 1 {
		t.Fatalf("ran = %d, want the post-wake assignment claimed once", ran)
	}
	doneAssignments, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(doneAssignments) != 1 {
		t.Fatalf("done = %+v, %v; want one completed assignment", doneAssignments, err)
	}
	if len(plans) < 3 {
		t.Fatalf("plans = %d, want the noop, the work plan and the goal plan", len(plans))
	}
}

// The reopen decision must be taken under the same lock as Stop: a candidate
// that lands during the planner pass increments the generation and keeps
// claims closed.
func TestReopenIfGenerationRespectsNewStop(t *testing.T) {
	state := &batchState{}
	gen := state.StopGeneration()
	if !state.ReopenIfGeneration(gen) {
		t.Fatal("a clean generation must reopen claims")
	}
	if state.Stopped() {
		t.Fatal("claims stayed closed after a clean reopen")
	}
	state.Stop()
	if state.ReopenIfGeneration(gen) {
		t.Fatal("a stop during the planner pass was cleared by the reopen")
	}
	if !state.Stopped() {
		t.Fatal("claims reopened despite the new candidate")
	}
	gen = state.StopGeneration()
	if !state.ReopenIfGeneration(gen) {
		t.Fatal("the handled candidate generation must reopen claims")
	}
	if state.Stopped() {
		t.Fatal("claims stayed closed after the handled candidate")
	}
}
