package timeline

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
)

func TestAgentWorkerSoftDeadlineWrapsUpInSameSession(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	resultJSON, _ := json.Marshal(WorkerResult{
		Evidence: []EvidenceDraft{{Target: "t", Summary: "observed", Body: "raw"}},
		Findings: []WorkerFinding{{Kind: FindingLead, Title: "wrap finding", Target: "t"}},
		Done:     true,
	})
	provider := &fakeProvider{responses: []llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "shell", Arguments: json.RawMessage(`{"command":"id"}`)}}},
		{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "task_result", Arguments: resultJSON}}},
	}}
	worker := &AgentWorker{
		Store: tl.st, TimelineStore: tl, Config: config.Config{Workspace: t.TempDir()},
		Provider: provider, Model: "test",
	}
	input := WorkerInput{
		Goal: Goal{RunID: runID, Description: "get flag"}, Assignment: assignment,
		SoftBudgetRemaining: -time.Second,
	}
	got, err := worker.Run(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Evidence) != 1 || len(got.Findings) != 1 {
		t.Fatalf("result = %+v", got)
	}
	if len(provider.requests) < 2 {
		t.Fatalf("requests = %d, want at least 2", len(provider.requests))
	}
	for _, spec := range provider.requests[0].Tools {
		if spec.Name == "shell" {
			t.Fatal("shell was still advertised during wrap-up")
		}
	}
	// Same transcript continues into task_result.
	var rejected bool
	for _, req := range provider.requests[1:] {
		for _, msg := range req.Messages {
			if msg.Role == "tool" && strings.Contains(msg.Content, "rejected: time budget") {
				rejected = true
			}
		}
	}
	if !rejected {
		t.Fatal("shell call was not rejected during wrap-up")
	}
}

type wrapConcludingWorker struct {
	concludeCalls int
	result        WorkerResult
}

func (w *wrapConcludingWorker) Run(_ context.Context, input WorkerInput) (WorkerResult, error) {
	if input.SoftBudgetRemaining == 0 {
		return WorkerResult{}, errors.New("soft deadline missing")
	}
	return w.result, nil
}

func (w *wrapConcludingWorker) Conclude(_ context.Context, _ WorkerInput, _ string) (WorkerResult, error) {
	w.concludeCalls++
	return WorkerResult{Findings: []WorkerFinding{{Kind: FindingLead, Title: "fallback"}}}, nil
}

func TestWrapUpSuccessDoesNotCallConclude(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &wrapConcludingWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "t", Summary: "observed", Body: "raw"}},
	}}
	service := &WorkerService{Store: tl, Worker: worker, SoftBudget: time.Millisecond, ConcludeTimeout: time.Second}
	if ran, err := service.RunOnce(ctx, runID, "w"); err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	if worker.concludeCalls != 0 {
		t.Fatalf("successful wrap-up called conclude %d times", worker.concludeCalls)
	}
}

type hardFailConcludingWorker struct{ concludeCalls int }

func (w *hardFailConcludingWorker) Run(_ context.Context, _ WorkerInput) (WorkerResult, error) {
	return WorkerResult{}, errors.New("timed out: " + ErrWorkerProcess.Error())
}

func (w *hardFailConcludingWorker) Conclude(_ context.Context, _ WorkerInput, _ string) (WorkerResult, error) {
	w.concludeCalls++
	return WorkerResult{Findings: []WorkerFinding{{Kind: FindingLead, Title: "hard fallback"}}}, nil
}

func TestHardWorkerFailureFallsBackToConclusion(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &hardFailConcludingWorker{}
	service := &WorkerService{Store: tl, Worker: worker, ConcludeTimeout: time.Second}
	if ran, err := service.RunOnce(ctx, runID, "w"); err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	if worker.concludeCalls != 1 {
		t.Fatalf("conclude calls = %d, want 1", worker.concludeCalls)
	}
}

func TestAgentWorkerBootstrapSoftDeadlineUsesSameWrapUp(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "t", Objective: "inventory", Phase: AssignmentPhaseBootstrap,
	})
	if err != nil {
		t.Fatal(err)
	}
	resultJSON, _ := json.Marshal(WorkerResult{
		Evidence: []EvidenceDraft{{Target: "t", Summary: "observed", Body: "raw"}},
		Done:     true,
	})
	provider := &fakeProvider{responses: []llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "task_result", Arguments: resultJSON}}},
	}}
	worker := &AgentWorker{
		Store: tl.st, TimelineStore: tl, Config: config.Config{Workspace: t.TempDir()},
		Provider: provider, Model: "test",
	}
	got, err := worker.Run(ctx, WorkerInput{
		Goal: Goal{RunID: runID, Description: "get flag"}, Assignment: assignment,
		SoftBudgetRemaining: -time.Second,
	})
	if err != nil || len(got.Evidence) != 1 {
		t.Fatalf("bootstrap wrap-up = %+v, %v", got, err)
	}
	if len(provider.requests) == 0 || len(provider.requests[0].Tools) == 0 {
		t.Fatal("wrap-up request missing tools")
	}
	for _, spec := range provider.requests[0].Tools {
		if spec.Name == "shell" || spec.Name == "http_request" {
			t.Fatalf("execution tool advertised during bootstrap wrap-up: %s", spec.Name)
		}
	}
}

func TestRemainingSoftBudgetSubtractsParentPreparation(t *testing.T) {
	if got := remainingSoftBudget(0, time.Now()); got != 0 {
		t.Fatalf("disabled budget = %s, want 0", got)
	}
	if got := remainingSoftBudget(50*time.Millisecond, time.Now().Add(-70*time.Millisecond)); got >= 0 {
		t.Fatalf("expired budget = %s, want a negative sentinel", got)
	}
	got := remainingSoftBudget(200*time.Millisecond, time.Now().Add(-50*time.Millisecond))
	if got <= 0 || got > 150*time.Millisecond {
		t.Fatalf("remaining = %s, want 0 < remaining <= 150ms", got)
	}
}
