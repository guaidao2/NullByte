package timeline

import (
	"context"
	"sync"
	"testing"
	"time"
)

type selectiveCancelWorker struct {
	mu      sync.Mutex
	started map[string]chan struct{}
	release map[string]chan struct{}
}

func newSelectiveCancelWorker(ids ...string) *selectiveCancelWorker {
	w := &selectiveCancelWorker{started: map[string]chan struct{}{}, release: map[string]chan struct{}{}}
	for _, id := range ids {
		w.started[id] = make(chan struct{})
		w.release[id] = make(chan struct{})
	}
	return w
}

func (w *selectiveCancelWorker) Run(ctx context.Context, input WorkerInput) (WorkerResult, error) {
	w.mu.Lock()
	started := w.started[input.Assignment.ID]
	release := w.release[input.Assignment.ID]
	w.mu.Unlock()
	close(started)
	select {
	case <-release:
		return WorkerResult{Evidence: []EvidenceDraft{{Target: input.Assignment.Target, Summary: "done", Body: "raw"}}}, nil
	case <-ctx.Done():
		return WorkerResult{}, ctx.Err()
	}
}

func TestApplyPlanCancelsPendingAssignment(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: tl, Workers: &WorkerService{Store: tl, Worker: &fakeWorker{}}}
	if err := service.applyPlanCancellations(ctx, runID, Plan{CancelAssignments: []string{assignment.ID}}); err != nil {
		t.Fatal(err)
	}
	got, err := tl.Assignments(ctx, runID, AssignmentCanceled)
	if err != nil || len(got) != 1 {
		t.Fatalf("canceled = %+v, %v", got, err)
	}
	if ran, err := service.Workers.RunOnce(ctx, runID, "w"); ran || err != nil {
		t.Fatalf("canceled pending assignment was claimed: %v, %v", ran, err)
	}
}

func TestCancelOneRunningAssignmentLeavesSibling(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	a, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "b"})
	if err != nil {
		t.Fatal(err)
	}
	worker := newSelectiveCancelWorker(a.ID, b.ID)
	service := &WorkerService{Store: tl, Worker: worker}
	doneA := make(chan error, 1)
	doneB := make(chan error, 1)
	go func() { _, err := service.RunOnce(ctx, runID, "wa"); doneA <- err }()
	go func() { _, err := service.RunOnce(ctx, runID, "wb"); doneB <- err }()
	<-worker.started[a.ID]
	<-worker.started[b.ID]
	if err := tl.CancelAssignment(ctx, runID, a.ID, "planner canceled"); err != nil {
		t.Fatal(err)
	}
	service.CancelAssignment(a.ID)
	// The canceled assignment's RunOnce goroutine may be either done channel;
	// wait for exactly one to stop and leave the other running.
	remaining := []chan error{doneA, doneB}
	var first error
	select {
	case first = <-doneA:
		remaining = []chan error{doneB}
	case first = <-doneB:
		remaining = []chan error{doneA}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled worker did not stop")
	}
	if first != nil {
		t.Fatalf("canceled worker returned error: %v", first)
	}
	select {
	case <-remaining[0]:
		t.Fatal("both workers stopped; only one assignment was canceled")
	default:
	}
	close(worker.release[a.ID])
	close(worker.release[b.ID])
	for _, done := range remaining {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("sibling worker: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("sibling worker did not finish")
		}
	}
	canceled, err := tl.Assignments(ctx, runID, AssignmentCanceled)
	if err != nil || len(canceled) != 1 || canceled[0].ID != a.ID {
		t.Fatalf("canceled = %+v, %v", canceled, err)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(done) != 1 || done[0].ID != b.ID {
		t.Fatalf("done = %+v, %v", done, err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings = %+v, %v; canceled assignment must not write evidence/finding", findings, err)
	}
}
