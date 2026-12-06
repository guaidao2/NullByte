package timeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/llm"
)

// A worker whose only findings are dropped (blank title or model-authored
// hint) and that wrote no evidence has not observed anything about the target.
// It must fail the assignment, not mint a "此路不通" negative fact.
func TestWorkerHintOnlyResultDoesNotMintDeadEnd(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &fakeWorker{result: WorkerResult{Findings: []WorkerFinding{
		{Kind: FindingHint, Title: "model-authored hint", Target: "workspace"},
		{Kind: FindingLead, Title: "   ", Target: "workspace"},
	}}}
	service := &WorkerService{Store: tl, Worker: worker}
	if ran, err := service.RunOnce(ctx, runID, "worker-a"); err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		if finding.Kind == FindingNegative || finding.Kind == FindingHint {
			t.Fatalf("filtered-only result must not write %q: %+v", finding.Kind, finding)
		}
	}
	failed, err := tl.Assignments(ctx, runID, AssignmentFailed)
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed = %+v, %v; want the assignment failed", failed, err)
	}
	failureEvents, err := tl.List(ctx, runID, Filter{Kinds: []string{EventAssignmentFailed}})
	if err != nil || len(failureEvents) != 1 {
		t.Fatalf("assignment_failed events = %+v, %v", failureEvents, err)
	}
	if !strings.Contains(failureEvents[0].Summary, "dropped 2 finding(s)") {
		t.Fatalf("failure reason must say how many findings were dropped: %q", failureEvents[0].Summary)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(done) != 0 {
		t.Fatalf("done = %+v, %v; unusable findings must not complete the assignment", done, err)
	}
}

// ParsePlan must not accept `null` or an object whose keys are all misspelled
// as a legitimate "do nothing" plan.
func TestParsePlanRejectsNullAndUnknownFields(t *testing.T) {
	for _, content := range []string{"null", `42`, `{"goalAcheived":true}`} {
		if _, err := ParsePlan(content); err == nil {
			t.Fatalf("ParsePlan(%q) = nil error, want a contract error", content)
		}
	}
	// A documented plan shape is still accepted, including a deliberate no-op.
	for _, content := range []string{`{"assignments":[],"note":""}`, `{}`} {
		if _, err := ParsePlan(content); err != nil {
			t.Fatalf("ParsePlan(%q) = %v, want accepted", content, err)
		}
	}
}

// An empty but valid repair answer is usable no-op feedback, not a fatal plan
// error. The note makes the lack of material change explicit.
func TestRepairAcceptsEmptyPlan(t *testing.T) {
	provider := &fakeProvider{responses: []llm.Response{
		{Content: `{"assignments":[{"target":"x"`},                                   // truncated
		{Content: `{"assignments":[],"findings":[],"goalAchieved":false,"note":""}`}, // empty repair
	}}
	planner := &LLMPlanner{Provider: provider, Model: "test", MaxTokens: 1024}
	plan, err := planner.Plan(context.Background(), PlanInput{Goal: Goal{Description: "get flag"}})
	if err != nil {
		t.Fatalf("empty repair should be a no-op plan, got error: %v", err)
	}
	if len(plan.Assignments) != 0 || plan.GoalAchieved {
		t.Fatalf("plan = %+v", plan)
	}
	if !strings.Contains(plan.Note, "no material change") {
		t.Fatalf("empty repair note = %q", plan.Note)
	}
}

// A non-scalar data value (an array of decoys) must not fail the whole plan.
func TestPlannerToleratesNonScalarFindingData(t *testing.T) {
	content := `{"assignments":[],"findings":[{"kind":"result","title":"cracked","data":{"decoys":["a","b"],"port":8080,"admin":true}}],"note":"ok"}`
	plan, err := ParsePlan(content)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Findings) != 1 {
		t.Fatalf("findings = %+v", plan.Findings)
	}
	data := plan.Findings[0].Data
	if data["decoys"] != `["a","b"]` {
		t.Fatalf("decoys = %q, want compact JSON", data["decoys"])
	}
	if data["port"] != "8080" || data["admin"] != "true" {
		t.Fatalf("scalar data = %+v", data)
	}
}

// task_result is a one-shot contract. A second, empty call must not erase the
// result the model already submitted.
func TestSecondTaskResultCannotEraseFirst(t *testing.T) {
	collector := &workerCollector{}
	executor := &workerExecutor{collector: collector}
	first, _ := json.Marshal(WorkerResult{
		Evidence: []EvidenceDraft{{Target: "t", Summary: "seen", Body: "raw"}},
		Findings: []WorkerFinding{{Kind: FindingResult, Title: "solved", Target: "t"}},
		Done:     true,
	})
	if _, err := executor.Execute(context.Background(), llm.ToolCall{Name: "task_result", Arguments: first}); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.Execute(context.Background(), llm.ToolCall{Name: "task_result", Arguments: json.RawMessage(`{"note":""}`)}); err != nil {
		t.Fatal(err)
	}
	result, ok := collector.result()
	if !ok || len(result.Evidence) != 1 || len(result.Findings) != 1 || !result.Done {
		t.Fatalf("result = %+v ok=%v; the second empty call erased the first", result, ok)
	}
	if strings.TrimSpace(result.Note) != "" {
		t.Fatalf("note = %q", result.Note)
	}
}
