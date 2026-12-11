package timeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/llm"
)

func callReadSubtimeline(args string) llm.ToolCall {
	return llm.ToolCall{Name: "read_subtimeline", Arguments: json.RawMessage(args)}
}

// toolEventWorker emits one subtimeline observation and then returns a finding.
type toolEventWorker struct {
	seen []ToolEvent
}

func (w *toolEventWorker) Run(ctx context.Context, input WorkerInput) (WorkerResult, error) {
	event := ToolEvent{
		Tool: "shell", ArgsSummary: "curl -H Authorization: Bearer super-secret-token http://chal",
		ResultSummary: "exit 0, 200 OK", ExitCode: 0, HasExit: true,
		StdoutBytes: 21, StderrBytes: 3, DurationMS: 7, RawSHA256: "abc123",
	}
	reportToolEvent(ctx, event)
	w.seen = append(w.seen, event)
	return WorkerResult{Findings: []WorkerFinding{{
		Kind: FindingLead, Title: "observed", Target: input.Assignment.Target, Body: "a lead",
	}}}, nil
}

func TestSubtimelineIsNotTheMainTimelineNorPlannerInput(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &scriptedPlanner{plans: []Plan{
		{Assignments: []AssignmentDraft{{Target: "http://chal", Objective: "probe login"}}},
		{GoalAchieved: true, GoalSummary: "done"},
	}}
	worker := &toolEventWorker{}
	service := &Service{
		Store: tl,
		Orchestrator: &Orchestrator{
			Store: tl, Planner: planner, MaxAssignments: 3,
		},
		Workers: &WorkerService{Store: tl, Worker: worker,
			// Only the operator's own configured secret is redacted.
			Secrets: []string{"super-secret-token"}},
	}
	if _, _, err := service.Run(ctx, runID, "svc-worker"); err != nil {
		t.Fatal(err)
	}

	// The tool call must not appear as a timeline event.
	events, err := tl.List(ctx, runID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == EventTool {
			t.Fatalf("tool call leaked into the main timeline: %+v", event)
		}
		if strings.Contains(event.Body, "super-secret-token") || strings.Contains(event.Body, "curl -H") {
			t.Fatalf("tool arguments leaked into the main timeline: %+v", event)
		}
	}

	// The planner input must not contain the tool console either.
	if len(planner.inputs) < 2 {
		t.Fatalf("planner calls = %d", len(planner.inputs))
	}
	for _, input := range planner.inputs {
		for _, event := range input.Events {
			if event.Kind == EventTool || strings.Contains(event.Body, "curl -H") {
				t.Fatalf("tool console leaked into planner input: %+v", event)
			}
		}
	}

	// The subtimeline is written, attributed to the assignment, and redacted.
	assignments, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(assignments) != 1 {
		t.Fatalf("assignments = %+v, %v", assignments, err)
	}
	subs, err := tl.SubEvents(ctx, runID, assignments[0].ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) != 1 {
		t.Fatalf("subtimeline = %+v", subs)
	}
	if subs[0].Tool != "shell" || subs[0].ExitCode != 0 || subs[0].StdoutBytes != 21 ||
		subs[0].StderrBytes != 3 || subs[0].RawSHA256 != "abc123" {
		t.Fatalf("subtimeline event = %+v", subs[0])
	}
	if strings.Contains(subs[0].ArgsSummary, "super-secret-token") {
		t.Fatalf("credential leaked into subtimeline args: %q", subs[0].ArgsSummary)
	}
}

func TestSubtimelineRetentionCapsOneAssignment(t *testing.T) {
	tl, runID := newTimeline(t)
	tl.SetSubEventRetention(DefaultSubEventRetention)
	ctx := context.Background()
	for i := 0; i < DefaultSubEventRetention+7; i++ {
		if _, err := tl.AppendSubEvent(ctx, SubEvent{
			RunID: runID, AssignmentID: "asg-1", Tool: "shell", ArgsSummary: fmt.Sprintf("cmd-%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	count, err := tl.SubEventCount(ctx, runID, "asg-1")
	if err != nil {
		t.Fatal(err)
	}
	if count != DefaultSubEventRetention {
		t.Fatalf("retention count = %d, want %d", count, DefaultSubEventRetention)
	}
	events, err := tl.SubEvents(ctx, runID, "asg-1", DefaultSubEventRetention)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != DefaultSubEventRetention {
		t.Fatalf("events = %d", len(events))
	}
	if events[0].ArgsSummary != fmt.Sprintf("cmd-%d", 7) {
		t.Fatalf("oldest retained = %q", events[0].ArgsSummary)
	}
}

func TestSubtimelineReadToolReturnsOnDemandHistory(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := tl.AppendSubEvent(ctx, SubEvent{
			RunID: runID, AssignmentID: "asg-1", Tool: "http_get", ResultSummary: fmt.Sprintf("r-%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := (&workerExecutor{ownAssignmentID: "asg-1", readSub: func(assignmentID string, lastN int) (string, error) {
		events, err := tl.SubEvents(ctx, runID, assignmentID, lastN)
		if err != nil {
			return "", err
		}
		data, err := json.Marshal(events)
		return string(data), err
	}}).Execute(ctx, callReadSubtimeline(`{"assignmentId":"asg-1","lastN":2}`))
	if err != nil {
		t.Fatal(err)
	}
	var got []SubEvent
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].ResultSummary != "r-2" {
		t.Fatalf("read_subtimeline = %+v", got)
	}
}

func TestSubtimelineRetentionDefaultsToKeepAll(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	const total = DefaultSubEventRetention + 7
	for i := 0; i < total; i++ {
		if _, err := tl.AppendSubEvent(ctx, SubEvent{
			RunID: runID, AssignmentID: "asg-all", Tool: "shell",
		}); err != nil {
			t.Fatal(err)
		}
	}
	count, err := tl.SubEventCount(ctx, runID, "asg-all")
	if err != nil {
		t.Fatal(err)
	}
	if count != total {
		t.Fatalf("count = %d, want all %d rows", count, total)
	}
	events, err := tl.SubEvents(ctx, runID, "asg-all", 0)
	if err != nil || len(events) != total {
		t.Fatalf("events = %d, %v", len(events), err)
	}
}
