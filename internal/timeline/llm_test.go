package timeline

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/agent"
	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
)

type fakeProvider struct {
	responses []llm.Response
	calls     int
	requests  []llm.Request
}

func (f *fakeProvider) ID() string { return "fake" }

func (f *fakeProvider) Chat(_ context.Context, req llm.Request) (llm.Response, error) {
	f.requests = append(f.requests, req)
	index := f.calls
	f.calls++
	if index >= len(f.responses) {
		return llm.Response{Content: `{}`}, nil
	}
	return f.responses[index], nil
}

func TestStartingScopeRenderedInPrompts(t *testing.T) {
	scope := "http://node4.anna.ns:29448/"
	plan := planInputText(PlanInput{Goal: Goal{Description: "get flag"}, Scope: scope})
	if !strings.Contains(plan, "## Starting scope") || !strings.Contains(plan, scope) {
		t.Fatalf("planner prompt missing scope: %s", plan)
	}
	worker := workerInputText(WorkerInput{
		Goal: Goal{Description: "get flag"}, Scope: scope,
		Assignment: Assignment{Target: "workspace", Objective: "inventory"},
	})
	if !strings.Contains(worker, "## Starting scope") || !strings.Contains(worker, scope) {
		t.Fatalf("worker prompt missing scope: %s", worker)
	}
}

func TestHumanHintsRenderedInPrompts(t *testing.T) {
	hint := Finding{Kind: FindingHint, Title: "hint", Body: "优先检查 login.php 的 passwd 参数"}
	plan := planInputText(PlanInput{
		Goal:     Goal{Description: "get flag"},
		Findings: []Finding{hint},
	})
	if !strings.Contains(plan, "## Hints") || !strings.Contains(plan, hint.Body) {
		t.Fatalf("planner prompt missing hint: %s", plan)
	}
	if strings.Count(plan, hint.Body) != 1 {
		t.Fatalf("hint must not be duplicated in the findings list: %s", plan)
	}
	worker := workerInputText(WorkerInput{
		Goal:       Goal{Description: "get flag"},
		Assignment: Assignment{Target: "workspace", Objective: "inventory"},
		Findings:   []Finding{hint},
	})
	if !strings.Contains(worker, "## Hints") || !strings.Contains(worker, hint.Body) {
		t.Fatalf("worker prompt missing hint: %s", worker)
	}
	if strings.Count(worker, hint.Body) != 1 {
		t.Fatalf("worker hint must not be duplicated: %s", worker)
	}
}

func TestParsePlanAcceptsFrom(t *testing.T) {
	plan, err := ParsePlan(`{"assignments":[{"target":"t","objective":"probe","from":["f1","f2"],"role":"scout"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Assignments) != 1 {
		t.Fatalf("plan = %+v", plan)
	}
	if len(plan.Assignments[0].FromFindings) != 2 || plan.Assignments[0].FromFindings[0] != "f1" {
		t.Fatalf("from = %+v", plan.Assignments[0].FromFindings)
	}
	if plan.Assignments[0].Role != "scout" {
		t.Fatalf("role = %q", plan.Assignments[0].Role)
	}
}

func TestLLMPlannerParsesPlan(t *testing.T) {
	provider := &fakeProvider{responses: []llm.Response{{Content: "```json\n" + `{
		"assignments":[{"target":"http://chal","objective":"probe upload"}],
		"findings":[{"kind":"lead","title":"upload exists","target":"http://chal/upload","body":"200"}],
		"goalAchieved":false,
		"note":"start with upload"
	}` + "\n```"}}}
	planner := &LLMPlanner{Provider: provider, Model: "test", MaxTokens: 1000}
	plan, err := planner.Plan(context.Background(), PlanInput{
		Goal: Goal{RunID: "run-1", Description: "get flag"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Assignments) != 1 || plan.Assignments[0].Objective != "probe upload" {
		t.Fatalf("plan = %+v", plan)
	}
	if len(plan.Findings) != 1 || plan.Findings[0].Title != "upload exists" {
		t.Fatalf("findings = %+v", plan.Findings)
	}
}

func TestLLMPlannerRepairsInvalidJSON(t *testing.T) {
	provider := &fakeProvider{responses: []llm.Response{
		{Content: "I will inspect the target first."},
		{Content: `{"assignments":[{"target":"http://chal","objective":"probe"}],"goalAchieved":false}`},
	}}
	planner := &LLMPlanner{Provider: provider, Model: "test", MaxTokens: 1000}
	plan, err := planner.Plan(context.Background(), PlanInput{Goal: Goal{Description: "get flag"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Assignments) != 1 || plan.Assignments[0].Objective != "probe" {
		t.Fatalf("plan = %+v", plan)
	}
	if provider.calls != 2 {
		t.Fatalf("provider calls = %d, want the original plus one repair turn", provider.calls)
	}
}

func TestConcludeRepairsInvalidJSON(t *testing.T) {
	provider := &fakeProvider{responses: []llm.Response{
		{Content: "summary without a JSON object"},
		{Content: `{"evidence":[],"findings":[],"note":"recovered summary","done":false}`},
	}}
	worker := &AgentWorker{Provider: provider, Model: "test"}
	result, err := worker.Conclude(context.Background(), WorkerInput{
		Goal: Goal{Description: "finish"},
	}, "worker timed out")
	if err != nil {
		t.Fatal(err)
	}
	if result.Note != "recovered summary" {
		t.Fatalf("result = %+v", result)
	}
	if provider.calls != 2 {
		t.Fatalf("provider calls = %d, want one repair turn", provider.calls)
	}
}

func TestTaskResultTruncatedJSONRejected(t *testing.T) {
	executor := &workerExecutor{collector: &workerCollector{}}
	_, err := executor.Execute(context.Background(), llm.ToolCall{
		Name: "task_result", Arguments: json.RawMessage(`{"evidence":[`),
	})
	if err == nil {
		t.Fatal("truncated task_result must be rejected so the model re-emits it")
	}
}

func TestParsePlanRejectsTruncatedJSON(t *testing.T) {
	if _, err := ParsePlan(`{"assignments":[`); err == nil {
		t.Fatal("truncated plan must not become an empty plan")
	}
}

func TestParseWorkerResultRepairsTruncatedJSON(t *testing.T) {
	result, err := ParseWorkerResult(`{"note":"partial","done":true`)
	if err != nil {
		t.Fatal(err)
	}
	if result.Note != "partial" || !result.Done {
		t.Fatalf("result = %+v", result)
	}
}

func TestTaskResultInvalidJSONDoesNotPanic(t *testing.T) {
	collector := &workerCollector{}
	executor := &workerExecutor{collector: collector}
	_, err := executor.Execute(context.Background(), llm.ToolCall{
		Name: "task_result", Arguments: json.RawMessage(`{"note":`),
	})
	if err == nil {
		t.Fatal("invalid task_result JSON should return a tool error")
	}
	if _, ok := collector.result(); ok {
		t.Fatal("invalid task_result must not be recorded")
	}
}

func TestAgentWorkerRepairsInvalidFinal(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	provider := &fakeProvider{responses: []llm.Response{
		{Content: "not json"},
		{Content: `{"note":"repaired","done":true}`},
	}}
	worker := &AgentWorker{
		Store: tl.st, Config: config.Config{Workspace: t.TempDir()},
		Provider: provider, Model: "test", Gate: agent.AllowAll{}, MaxIterations: 2,
	}
	result, err := worker.Run(ctx, WorkerInput{
		Goal: Goal{RunID: runID, Description: "get flag"}, Assignment: assignment,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Note != "repaired" || provider.calls != 2 {
		t.Fatalf("result = %+v, calls = %d", result, provider.calls)
	}
}

func TestAgentWorkerCapturesTaskResult(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "probe upload"})
	if err != nil {
		t.Fatal(err)
	}
	resultJSON := `{
		"evidence":[{"target":"http://chal/upload","summary":"200 OK","body":"upload accepted","hash":"sha-1"}],
		"findings":[{"kind":"lead","title":"upload accepted","target":"http://chal/upload","body":"check bypass","evidenceIndexes":[0]}],
		"note":"probe done","done":true
	}`
	provider := &fakeProvider{responses: []llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "call-1", Name: "task_result", Arguments: json.RawMessage(resultJSON)}}},
		{Content: "done"},
	}}
	worker := &AgentWorker{
		Store: tl.st, Config: config.Config{Workspace: t.TempDir()},
		Provider: provider, Model: "test", Gate: agent.AllowAll{}, MaxIterations: 5,
	}
	result, err := worker.Run(ctx, WorkerInput{
		Goal:       Goal{RunID: runID, Description: "get flag"},
		Assignment: assignment,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Evidence) != 1 || len(result.Findings) != 1 || result.Findings[0].EvidenceIndexes[0] != 0 {
		t.Fatalf("worker result = %+v", result)
	}
}

// The repair turn must carry the original task. Without it the model answers
// "no task data was provided" and the assignment silently fails with an empty
// result (observed on deepseek-flash: every worker returned empty).
func TestRepairResultCarriesTaskContext(t *testing.T) {
	provider := &fakeProvider{responses: []llm.Response{
		{Content: `{"evidence":[]`},
		{Content: `{"evidence":[],"findings":[],"note":"nothing gathered","done":true}`},
	}}
	worker := &AgentWorker{Provider: provider, Model: "test"}
	input := WorkerInput{
		Goal:  Goal{Description: "get flag"},
		Scope: "http://target",
		Assignment: Assignment{
			Phase: AssignmentPhaseSolve, Target: "http://target",
			Objective: "probe the login form",
		},
	}
	got, err := worker.repairResult(context.Background(), input, "TOOL [shell]: curl -i / -> HTTP/1.1 200 OK", `{"evidence":[]`, errors.New("bad json"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Note != "nothing gathered" {
		t.Fatalf("repaired result = %+v", got)
	}
	if len(provider.requests) < 1 {
		t.Fatalf("requests = %d", len(provider.requests))
	}
	prompt := provider.requests[0].Messages[0].Content
	for _, want := range []string{"## Assignment", "probe the login form", "get flag", "http://target", "never invent evidence", "## Tool transcript from this run", "HTTP/1.1 200 OK"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("repair prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestWorkerFindingToleratesScalarData(t *testing.T) {
	var result WorkerResult
	raw := `{"findings":[{"kind":"asset","title":"svc","data":{"port":8080,"tls":true,"note":"x","ratio":0.5}}]}`
	if err := decodeJSONObjectStrict(raw, &result); err != nil {
		t.Fatal(err)
	}
	got := result.Findings[0].Data
	want := map[string]string{"port": "8080", "tls": "true", "note": "x", "ratio": "0.5"}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("data[%s]=%q, want %q", key, got[key], value)
		}
	}
}
