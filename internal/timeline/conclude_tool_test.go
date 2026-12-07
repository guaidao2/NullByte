package timeline

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
)

type toolProvider struct {
	fakeProvider
}

func (p *toolProvider) SupportsToolCalling() bool { return true }

func concludeTestInput(t *testing.T) (*Store, WorkerInput, Event, Assignment) {
	t.Helper()
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "w", Kind: EventEvidence, AssignmentID: assignment.ID,
		Summary: "observed", Body: "evidence-body-SECRET",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AppendSubEvent(ctx, SubEvent{
		RunID: runID, AssignmentID: assignment.ID, Tool: "shell",
		ArgsSummary: "curl /admin", ResultSummary: "HTTP 200 admin", HasExit: true, ExitCode: 0,
	}); err != nil {
		t.Fatal(err)
	}
	return tl, WorkerInput{
		Goal:       Goal{RunID: runID, Description: "get flag"},
		Assignment: assignment,
	}, evidence, assignment
}

func concludeToolCall(name, args string) llm.ToolCall {
	return llm.ToolCall{ID: "call-" + name, Name: name, Arguments: json.RawMessage(args)}
}

func TestConcludeUsesReadOnlyTimelineTool(t *testing.T) {
	tl, input, evidence, _ := concludeTestInput(t)
	// Another assignment in the same run must stay unreadable even if the model
	// passes its id to the tool.
	other, err := tl.Assign(context.Background(), input.Goal.RunID, AssignmentDraft{Target: "other", Objective: "other"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AppendSubEvent(context.Background(), SubEvent{
		RunID: input.Goal.RunID, AssignmentID: other.ID, Tool: "shell",
		ResultSummary: "OTHER-ASSIGNMENT-SECRET", HasExit: true,
	}); err != nil {
		t.Fatal(err)
	}
	final := `{"findings":[{"kind":"lead","title":"admin route","detail":"admin route is exposed"}],"note":"used timeline"}`
	provider := &toolProvider{fakeProvider: fakeProvider{responses: []llm.Response{
		{ToolCalls: []llm.ToolCall{concludeToolCall("timeline_query", `{"what":"events","limit":5}`)}},
		{ToolCalls: []llm.ToolCall{concludeToolCall("timeline_query", `{"what":"evidence","id":"`+evidence.ID+`"}`)}},
		{ToolCalls: []llm.ToolCall{concludeToolCall("timeline_query", `{"what":"subevents","assignment_id":"`+other.ID+`"}`)}},
		{Content: final},
	}}}
	worker := &AgentWorker{Provider: provider, Model: "test", TimelineStore: tl}
	result, err := worker.Conclude(context.Background(), input, "soft budget")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 1 || result.Findings[0].Kind != FindingLead {
		t.Fatalf("result = %+v", result)
	}
	if len(provider.requests) != 4 {
		t.Fatalf("requests = %d, want 4", len(provider.requests))
	}
	if len(provider.requests[0].Tools) != 1 || provider.requests[0].Tools[0].Name != "timeline_query" {
		t.Fatalf("tools = %+v", provider.requests[0].Tools)
	}
	var transcript strings.Builder
	for _, msg := range provider.requests[3].Messages {
		if msg.Role == "tool" {
			transcript.WriteString(msg.Content)
		}
	}
	for _, want := range []string{"evidence-body-SECRET", "curl /admin", "HTTP 200 admin"} {
		if !strings.Contains(transcript.String(), want) {
			t.Fatalf("tool transcript missing %q:\n%s", want, transcript.String())
		}
	}
	if strings.Contains(transcript.String(), "OTHER-ASSIGNMENT-SECRET") {
		t.Fatalf("conclusion read another assignment's subevents:\n%s", transcript.String())
	}
}

func TestConcludeRejectsWriteTools(t *testing.T) {
	tl, input, _, _ := concludeTestInput(t)
	provider := &toolProvider{fakeProvider: fakeProvider{responses: []llm.Response{
		{ToolCalls: []llm.ToolCall{concludeToolCall("write_file", `{"path":"pwn"}`)}},
		{Content: `{"findings":[{"kind":"lead","title":"next"}],"note":"ok"}`},
	}}}
	worker := &AgentWorker{Provider: provider, Model: "test", TimelineStore: tl}
	if _, err := worker.Conclude(context.Background(), input, "failed"); err != nil {
		t.Fatal(err)
	}
	if len(provider.requests) != 2 {
		t.Fatalf("requests = %d", len(provider.requests))
	}
	lastTool := ""
	for _, msg := range provider.requests[1].Messages {
		if msg.Role == "tool" {
			lastTool = msg.Content
		}
	}
	if !strings.Contains(lastTool, "unknown tool") {
		t.Fatalf("write tool was not rejected: %q", lastTool)
	}
}

func TestConcludeFallsBackWithoutToolProvider(t *testing.T) {
	tl, input, _, _ := concludeTestInput(t)
	provider := &fakeProvider{responses: []llm.Response{{
		Content: `{"findings":[{"kind":"lead","title":"fallback"}],"note":"bounded tail"}`,
	}}}
	worker := &AgentWorker{Provider: provider, Model: "test", TimelineStore: tl}
	result, err := worker.Conclude(context.Background(), input, "failed")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 1 || result.Findings[0].Title != "fallback" {
		t.Fatalf("result = %+v", result)
	}
	if len(provider.requests) != 1 || len(provider.requests[0].Tools) != 0 {
		t.Fatalf("fallback should make one tool-less call: %+v", provider.requests)
	}
}

func TestConcludeToolLoopHasNoStepCap(t *testing.T) {
	tl, input, _, _ := concludeTestInput(t)
	const rounds = 12
	responses := make([]llm.Response, 0, rounds+1)
	for i := 0; i < rounds; i++ {
		responses = append(responses, llm.Response{ToolCalls: []llm.ToolCall{
			concludeToolCall("timeline_query", `{"what":"events"}`),
		}})
	}
	responses = append(responses, llm.Response{
		Content: `{"findings":[{"kind":"lead","title":"after many reads"}],"note":"done"}`,
	})
	provider := &toolProvider{fakeProvider: fakeProvider{responses: responses}}
	worker := &AgentWorker{Provider: provider, Model: "test", TimelineStore: tl}
	result, err := worker.Conclude(context.Background(), input, "failed")
	if err != nil {
		t.Fatalf("no step cap should end with the model's final answer: %v", err)
	}
	if len(result.Findings) != 1 || result.Findings[0].Title != "after many reads" {
		t.Fatalf("result = %+v", result)
	}
	if len(provider.requests) != rounds+1 {
		t.Fatalf("requests = %d, want %d", len(provider.requests), rounds+1)
	}
}

type blockingConcludeProvider struct{}

func (p *blockingConcludeProvider) ID() string                { return "blocking" }
func (p *blockingConcludeProvider) SupportsToolCalling() bool { return true }
func (p *blockingConcludeProvider) Chat(ctx context.Context, _ llm.Request) (llm.Response, error) {
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func TestConcludeToolLoopEndsOnContextTimeout(t *testing.T) {
	tl, input, _, _ := concludeTestInput(t)
	worker := &AgentWorker{Provider: &blockingConcludeProvider{}, Model: "test", TimelineStore: tl}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := worker.Conclude(ctx, input, "failed")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context deadline", err)
	}
}

func TestConcludeRoundCapOneForcesFinalJSON(t *testing.T) {
	tl, input, _, _ := concludeTestInput(t)
	first := llm.Response{ToolCalls: []llm.ToolCall{
		concludeToolCall("timeline_query", `{"what":"events"}`),
		concludeToolCall("timeline_query", `{"what":"findings"}`),
	}}
	// Two calls in one provider response still consume one round; the next
	// call is the forced tool-less summary.
	provider := &toolProvider{fakeProvider: fakeProvider{responses: []llm.Response{
		first,
		{Content: `{"findings":[{"kind":"lead","title":"after one round"}],"note":"done"}`},
	}}}
	worker := &AgentWorker{Provider: provider, Model: "test", TimelineStore: tl, ConcludeSteps: 1}
	result, err := worker.Conclude(context.Background(), input, "failed")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 1 || result.Findings[0].Title != "after one round" {
		t.Fatalf("result = %+v", result)
	}
	if len(provider.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(provider.requests))
	}
	if len(provider.requests[1].Tools) != 0 {
		t.Fatalf("final round still had tools: %+v", provider.requests[1].Tools)
	}
}

func TestConcludeRoundCapThreeAllowsThreeRounds(t *testing.T) {
	tl, input, _, _ := concludeTestInput(t)
	responses := make([]llm.Response, 0, 4)
	for i := 0; i < 3; i++ {
		responses = append(responses, llm.Response{ToolCalls: []llm.ToolCall{
			concludeToolCall("timeline_query", `{"what":"events"}`),
		}})
	}
	responses = append(responses, llm.Response{
		Content: `{"findings":[{"kind":"lead","title":"after three rounds"}],"note":"done"}`,
	})
	provider := &toolProvider{fakeProvider: fakeProvider{responses: responses}}
	worker := &AgentWorker{Provider: provider, Model: "test", TimelineStore: tl, ConcludeSteps: 3}
	result, err := worker.Conclude(context.Background(), input, "failed")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 1 || result.Findings[0].Title != "after three rounds" {
		t.Fatalf("result = %+v", result)
	}
	if len(provider.requests) != 4 || len(provider.requests[3].Tools) != 0 {
		t.Fatalf("requests=%d finalTools=%d", len(provider.requests), len(provider.requests[3].Tools))
	}
}

func TestConcludeRoundCapTwoAllowsTwoRounds(t *testing.T) {
	tl, input, _, _ := concludeTestInput(t)
	responses := []llm.Response{
		{ToolCalls: []llm.ToolCall{concludeToolCall("timeline_query", `{"what":"events"}`)}},
		{ToolCalls: []llm.ToolCall{concludeToolCall("timeline_query", `{"what":"findings"}`)}},
		{Content: `{"findings":[{"kind":"lead","title":"after two rounds"}],"note":"done"}`},
	}
	provider := &toolProvider{fakeProvider: fakeProvider{responses: responses}}
	worker := &AgentWorker{Provider: provider, Model: "test", TimelineStore: tl, ConcludeSteps: 2}
	result, err := worker.Conclude(context.Background(), input, "failed")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 1 || len(provider.requests) != 3 || len(provider.requests[2].Tools) != 0 {
		t.Fatalf("result=%+v requests=%d", result, len(provider.requests))
	}
}
