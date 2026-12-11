package timeline

import (
	"context"
	"errors"
	"testing"
	"time"
)

// blockingConcludingWorker waits for its context to expire, then supplies a
// conclusion. It models a worker that hits the soft budget mid-run.
type blockingConcludingWorker struct {
	concludeCalls int
	conclusion    WorkerResult
}

func (w *blockingConcludingWorker) Run(_ context.Context, input WorkerInput) (WorkerResult, error) {
	if input.SoftBudgetRemaining == 0 {
		return WorkerResult{}, errors.New("soft deadline was not delivered")
	}
	return WorkerResult{}, errors.New("wrap-up produced no result")
}

func (w *blockingConcludingWorker) Conclude(_ context.Context, _ WorkerInput, _ string) (WorkerResult, error) {
	w.concludeCalls++
	return w.conclusion, nil
}

func TestSoftBudgetFallsBackToConclusion(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &blockingConcludingWorker{conclusion: WorkerResult{
		Findings: []WorkerFinding{{Kind: FindingLead, Title: "partial observation", Target: "http://chal"}},
	}}
	service := &WorkerService{
		Store: tl, Worker: worker,
		SoftBudget: 20 * time.Millisecond, ConcludeTimeout: time.Second,
	}
	ran, err := service.RunOnce(ctx, runID, "worker-a")
	if err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	if worker.concludeCalls != 1 {
		t.Fatalf("conclude calls = %d, want 1", worker.concludeCalls)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(done) != 1 {
		t.Fatalf("done = %+v, %v", done, err)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventAssignmentConcluded}})
	if err != nil || len(events) != 1 {
		t.Fatalf("assignment_concluded = %+v, %v", events, err)
	}
}

func TestSoftBudgetZeroMeansNoDeadline(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &fakeWorker{err: errors.New("done")}
	service := &WorkerService{Store: tl, Worker: worker, SoftBudget: 0}
	// The fake worker fails immediately; only the run attempt matters here.
	_, _ = service.RunOnce(ctx, runID, "worker-a")
	if worker.calls != 1 {
		t.Fatalf("worker calls = %d", worker.calls)
	}
}
