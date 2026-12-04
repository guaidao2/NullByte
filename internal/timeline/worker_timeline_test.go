package timeline

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
)

// TestAgentWorkerCanCallTimelineTool proves the worker registry exposes the
// bounded read tool and that a real tool call is executed (not just offered).
func TestAgentWorkerCanCallTimelineTool(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	addToolFinding(t, tl, runID, FindingLead, "existing lead", "seen earlier", "")
	assignment, err := tl.Assign(context.Background(), runID, AssignmentDraft{
		Target: "http://chal", Objective: "probe",
	})
	if err != nil {
		t.Fatal(err)
	}
	taskResult, _ := json.Marshal(WorkerResult{
		Evidence: []EvidenceDraft{{Target: "http://chal", Summary: "seen", Body: "raw"}},
		Findings: []WorkerFinding{{Kind: FindingResult, Title: "probed", Target: "http://chal"}},
		Note:     "used the timeline tool",
		Done:     true,
	})
	provider := &fakeProvider{responses: []llm.Response{
		{ToolCalls: []llm.ToolCall{plannerToolCall("w1", `{"query":"overview","limit":5}`)}},
		{ToolCalls: []llm.ToolCall{{
			ID: "w2", Name: "task_result", Arguments: taskResult,
		}}},
		{Content: "done"},
	}}
	var observed []ToolEvent
	worker := &AgentWorker{
		Store: tl.st, TimelineStore: tl, Config: config.Config{Workspace: t.TempDir()},
		Provider: provider, Model: "test",
		ToolEvents: func(event ToolEvent) { observed = append(observed, event) },
	}
	result, err := worker.Run(context.Background(), WorkerInput{
		Goal: goal, Assignment: assignment,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Evidence) != 1 || len(result.Findings) != 1 || !result.Done {
		t.Fatalf("result = %+v", result)
	}
	if provider.calls != 3 {
		t.Fatalf("provider calls = %d, want timeline + task_result + final", provider.calls)
	}
	timelineOffered := false
	for _, spec := range provider.requests[0].Tools {
		if spec.Name == "timeline" {
			timelineOffered = true
		}
	}
	if !timelineOffered {
		t.Fatal("worker was not offered the timeline tool")
	}
	timelineCalled := false
	for _, event := range observed {
		if event.Tool == "timeline" {
			timelineCalled = true
		}
	}
	if !timelineCalled {
		t.Fatalf("timeline tool call was not executed: %+v", observed)
	}
}
