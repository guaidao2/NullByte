package timeline

import (
	"context"
	"errors"
	"testing"
	"time"
)

type emptyResultConcludingWorker struct {
	conclusion    WorkerResult
	concludeCalls int
	inputs        []WorkerInput
}

func (w *emptyResultConcludingWorker) Run(_ context.Context, _ WorkerInput) (WorkerResult, error) {
	return WorkerResult{Note: "wrap-up had no evidence"}, nil
}

func (w *emptyResultConcludingWorker) Conclude(_ context.Context, input WorkerInput, _ string) (WorkerResult, error) {
	w.concludeCalls++
	w.inputs = append(w.inputs, input)
	return w.conclusion, nil
}

func TestEmptyResultFallsBackToConclude(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &emptyResultConcludingWorker{conclusion: WorkerResult{
		Findings: []WorkerFinding{{Kind: FindingAsset, Title: "salvaged inventory", Target: "t"}},
	}}
	service := &WorkerService{Store: tl, Worker: worker, ConcludeTimeout: time.Second}
	ran, err := service.RunOnce(ctx, runID, "w")
	if err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	if worker.concludeCalls != 1 {
		t.Fatalf("conclude calls = %d, want 1", worker.concludeCalls)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(done) != 1 {
		t.Fatalf("done = %+v, %v; empty result should be concluded, not errEmpty", done, err)
	}
	concluded, err := tl.List(ctx, runID, Filter{Kinds: []string{EventAssignmentConcluded}})
	if err != nil || len(concluded) != 1 {
		t.Fatalf("assignment_concluded = %+v, %v", concluded, err)
	}
}

func TestEmptyResultConcludeWithoutOutputStillFails(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &emptyResultConcludingWorker{}
	service := &WorkerService{Store: tl, Worker: worker, ConcludeTimeout: time.Second}
	ran, err := service.RunOnce(ctx, runID, "w")
	if !ran || !errors.Is(err, errEmptyWorkerResult) {
		t.Fatalf("run once = %v, %v; want errEmptyWorkerResult", ran, err)
	}
	if worker.concludeCalls != 1 {
		t.Fatalf("conclude calls = %d, want 1", worker.concludeCalls)
	}
	failed, err := tl.Assignments(ctx, runID, AssignmentFailed)
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed = %+v, %v", failed, err)
	}
}

func TestEmptyResultConcludeNoteOnlyStillFails(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &emptyResultConcludingWorker{conclusion: WorkerResult{Note: "only a note"}}
	service := &WorkerService{Store: tl, Worker: worker, ConcludeTimeout: time.Second}
	if ran, err := service.RunOnce(ctx, runID, "w"); !ran || !errors.Is(err, errEmptyWorkerResult) {
		t.Fatalf("run once = %v, %v; note-only conclusion must stay errEmpty", ran, err)
	}
}

func TestEmptyResultConcludeUnusableKindStillFails(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &emptyResultConcludingWorker{conclusion: WorkerResult{
		Findings: []WorkerFinding{{Kind: FindingResult, Title: "not allowed", Target: "t"}},
	}}
	service := &WorkerService{Store: tl, Worker: worker, ConcludeTimeout: time.Second}
	if ran, err := service.RunOnce(ctx, runID, "w"); !ran || !errors.Is(err, errEmptyWorkerResult) {
		t.Fatalf("run once = %v, %v; unusable kind must stay errEmpty", ran, err)
	}
}

type cancelDuringConcludeWorker struct {
	cancel     context.CancelFunc
	conclusion WorkerResult
}

func (w *cancelDuringConcludeWorker) Run(_ context.Context, _ WorkerInput) (WorkerResult, error) {
	return WorkerResult{Note: "empty"}, nil
}

func (w *cancelDuringConcludeWorker) Conclude(_ context.Context, _ WorkerInput, _ string) (WorkerResult, error) {
	w.cancel()
	return w.conclusion, nil
}

func TestEmptyResultCancelDuringConcludeDoesNotApply(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &cancelDuringConcludeWorker{
		cancel: cancel,
		conclusion: WorkerResult{Findings: []WorkerFinding{{
			Kind: FindingAsset, Title: "late conclusion", Target: "t",
		}}},
	}
	service := &WorkerService{Store: tl, Worker: worker, ConcludeTimeout: time.Second}
	ran, err := service.RunOnce(ctx, runID, "w")
	if !ran || !errors.Is(err, context.Canceled) {
		t.Fatalf("run once = %v, %v; want context.Canceled", ran, err)
	}
	findings, ferr := tl.Findings(context.Background(), runID, 0)
	if ferr != nil || len(findings) != 0 {
		t.Fatalf("canceled conclusion wrote findings: %+v, %v", findings, ferr)
	}
	done, derr := tl.Assignments(context.Background(), runID, AssignmentDone)
	if derr != nil || len(done) != 0 {
		t.Fatalf("canceled conclusion completed assignment: %+v, %v", done, derr)
	}
	failed, ferr := tl.Assignments(context.Background(), runID, AssignmentFailed)
	if ferr != nil || len(failed) != 1 {
		t.Fatalf("failed = %+v, %v", failed, ferr)
	}
}
