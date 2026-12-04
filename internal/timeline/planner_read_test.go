package timeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
)

func plannerToolCall(id, args string) llm.ToolCall {
	return llm.ToolCall{ID: id, Name: "timeline", Arguments: json.RawMessage(args)}
}

// TestPlannerReadsOverviewThenGetThenPlans is the end-to-end contract: the
// first prompt carries only the compact overview, the model pulls two bounded
// slices, and the final plan parses exactly like the legacy path.
func TestPlannerReadsOverviewThenGetThenPlans(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	ctx := context.Background()
	finding := addToolFinding(t, tl, runID, FindingLead, "login surface", "found login", "long detail")
	if _, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "worker", Kind: EventMessage,
		Summary: "UNIQUE_RAW_EVENT_SUMMARY_SHOULD_NOT_BE_IN_PROMPT", Body: "raw body",
	}); err != nil {
		t.Fatal(err)
	}
	provider := &fakeProvider{responses: []llm.Response{
		{ToolCalls: []llm.ToolCall{plannerToolCall("t1", `{"query":"overview","limit":5}`)}},
		{ToolCalls: []llm.ToolCall{plannerToolCall("t2", `{"query":"get","id":"`+finding.ID+`"}`)}},
		{Content: `{"assignments":[{"target":"http://chal","objective":"probe login","from":["` + finding.ID + `"]}],"goalAchieved":false,"note":"read enough"}`},
	}}
	planner := &LLMPlanner{
		Provider: provider, Model: "test", MaxTokens: 2000,
		Store: tl, ReadBudget: 5 * time.Second,
	}
	plan, err := planner.Plan(ctx, PlanInput{RunID: runID, Goal: goal})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Assignments) != 1 || plan.Assignments[0].Objective != "probe login" {
		t.Fatalf("plan = %+v", plan)
	}
	if provider.calls != 3 {
		t.Fatalf("provider calls = %d, want overview + get + plan", provider.calls)
	}
	first := provider.requests[0]
	if len(first.Messages) != 1 || !strings.Contains(first.Messages[0].Content, "## Compact overview") {
		t.Fatalf("first prompt missing compact overview: %+v", first.Messages)
	}
	if !strings.Contains(first.Messages[0].Content, "login surface") {
		t.Fatalf("overview must include recent findings")
	}
	if strings.Contains(first.Messages[0].Content, "UNIQUE_RAW_EVENT_SUMMARY_SHOULD_NOT_BE_IN_PROMPT") {
		t.Fatal("the planner prompt must not contain the raw event window")
	}
	if len(first.Tools) != 1 || first.Tools[0].Name != "timeline" {
		t.Fatalf("planner tools = %+v, want only timeline", first.Tools)
	}
	for _, req := range provider.requests {
		for _, spec := range req.Tools {
			if spec.Name == "shell" || spec.Name == "write_file" || spec.Name == "edit_file" {
				t.Fatalf("planner was offered write/shell tool %q", spec.Name)
			}
		}
	}
	// The second turn must contain the overview tool result and the third the
	// single-record detail, so the model saw bounded data rather than nothing.
	if !messagesContain(provider.requests[1].Messages, "recentFindings") {
		t.Fatalf("overview tool result missing from second turn")
	}
	if !messagesContain(provider.requests[2].Messages, finding.ID) {
		t.Fatalf("get tool result missing from third turn")
	}
}

func messagesContain(messages []llm.Message, text string) bool {
	for _, message := range messages {
		if strings.Contains(message.Content, text) {
			return true
		}
	}
	return false
}

// TestPlannerReadHasNoStepCapWhenBudgetIsZero proves 0 means "no wall clock"
// and does not silently introduce an iteration limit.
func TestPlannerReadHasNoStepCapWhenBudgetIsZero(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	const toolSteps = 35
	responses := make([]llm.Response, 0, toolSteps+1)
	for i := 0; i < toolSteps; i++ {
		responses = append(responses, llm.Response{
			ToolCalls: []llm.ToolCall{plannerToolCall("loop", `{"query":"frontier","limit":3}`)},
		})
	}
	responses = append(responses, llm.Response{Content: `{"assignments":[{"target":"http://chal","objective":"continue"}],"goalAchieved":false}`})
	provider := &fakeProvider{responses: responses}
	planner := &LLMPlanner{Provider: provider, Model: "test", MaxTokens: 2000, Store: tl, ReadBudget: 0}
	plan, err := planner.Plan(context.Background(), PlanInput{RunID: runID, Goal: goal})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Assignments) != 1 {
		t.Fatalf("plan = %+v", plan)
	}
	if provider.calls != toolSteps+1 {
		t.Fatalf("provider calls = %d, want %d (no hidden step cap)", provider.calls, toolSteps+1)
	}
}

type blockingTimelineProvider struct {
	calls int
}

func (p *blockingTimelineProvider) ID() string { return "blocking" }

func (p *blockingTimelineProvider) Chat(ctx context.Context, _ llm.Request) (llm.Response, error) {
	p.calls++
	select {
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	case <-time.After(2 * time.Millisecond):
	}
	return llm.Response{ToolCalls: []llm.ToolCall{
		plannerToolCall("loop", `{"query":"overview","limit":2}`),
	}}, nil
}

// TestPlannerReadStopsOnWallClock checks that a model which never emits a plan
// is stopped by plannerReadSeconds (the only loop bound). The read window is
// recoverable: Plan then tries the legacy single-shot path, and only returns an
// error if that fallback also fails.
func TestPlannerReadStopsOnWallClock(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	provider := &blockingTimelineProvider{}
	planner := &LLMPlanner{
		Provider: provider, Model: "test", MaxTokens: 2000,
		Store: tl, ReadBudget: 40 * time.Millisecond,
	}
	_, err := planner.Plan(context.Background(), PlanInput{RunID: runID, Goal: goal})
	if err == nil {
		t.Fatal("a never-ending read loop and failing fallback must return an error")
	}
	if provider.calls == 0 {
		t.Fatal("provider was never called")
	}
	if provider.calls > 1000 {
		t.Fatalf("read loop ran %d calls in 40ms; unexpected spin", provider.calls)
	}
}

// fallbackProvider never plans during the bounded read loop, but answers the
// single-shot fallback with a valid plan.
type fallbackProvider struct {
	calls int
}

func (p *fallbackProvider) ID() string { return "fallback" }

func (p *fallbackProvider) Chat(ctx context.Context, _ llm.Request) (llm.Response, error) {
	p.calls++
	if p.calls == 1 {
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	return llm.Response{Content: `{"assignments":[{"target":"http://chal","objective":"fallback plan"}],"goalAchieved":false}`}, nil
}

// A planner read-window timeout must degrade to the legacy single-shot plan
// instead of failing the run and leaving it active.
func TestPlannerReadTimeoutFallsBackToSingleShot(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	provider := &fallbackProvider{}
	planner := &LLMPlanner{
		Provider: provider, Model: "test", MaxTokens: 2000,
		Store: tl, ReadBudget: 30 * time.Millisecond,
	}
	plan, err := planner.Plan(context.Background(), PlanInput{RunID: runID, Goal: goal})
	if err != nil {
		t.Fatalf("read-window timeout must fall back, not fail: %v", err)
	}
	if len(plan.Assignments) != 1 || plan.Assignments[0].Objective != "fallback plan" {
		t.Fatalf("fallback plan = %+v", plan)
	}
	if provider.calls != 2 {
		t.Fatalf("provider calls = %d, want read attempt + fallback", provider.calls)
	}
}
