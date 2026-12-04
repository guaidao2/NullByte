package timeline

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/llm"
)

func seedToolRun(t *testing.T) (*Store, string, Goal) {
	t.Helper()
	tl, runID := newTimeline(t)
	goal, err := tl.EnsureGoal(context.Background(), runID, "get flag", "submit the flag")
	if err != nil {
		t.Fatal(err)
	}
	return tl, runID, goal
}

func addToolFinding(t *testing.T, tl *Store, runID, kind, title, summary, body string) Finding {
	t.Helper()
	evidence, source := addOwnedEvidence(t, tl, runID, "test", title+" observed", body)
	finding, err := tl.AddFinding(context.Background(), Finding{
		RunID: runID, Actor: "test", Kind: kind, Title: title, Summary: summary,
		Body: body, Status: StatusOpen, EvidenceIDs: []string{evidence.ID},
		SourceAssignmentID: source.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return finding
}

func toolCall(t *testing.T, args string) llm.ToolCall {
	t.Helper()
	if !json.Valid([]byte(args)) {
		t.Fatalf("invalid test args: %s", args)
	}
	return llm.ToolCall{ID: "call-1", Name: "timeline", Arguments: json.RawMessage(args)}
}

func TestTimelineToolOverviewCapsAndTruncation(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		addToolFinding(t, tl, runID, FindingNegative, "dead", "no path", "")
	}
	for i := 0; i < 3; i++ {
		if _, err := tl.Assign(ctx, runID, AssignmentDraft{
			Target: "http://chal", Objective: "probe " + string(rune('a'+i)),
		}); err != nil {
			t.Fatal(err)
		}
	}
	tool := NewTimelineTool(tl, runID, goal)
	out, err := tool.Execute(ctx, toolCall(t, `{"query":"overview","limit":2}`))
	if err != nil {
		t.Fatal(err)
	}
	var view timelineOverviewView
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatal(err)
	}
	if view.Bounds.Limit != 2 {
		t.Fatalf("limit = %d, want 2", view.Bounds.Limit)
	}
	if len(view.OpenAssignments) > 2 || !view.Bounds.AssignmentsTruncated {
		t.Fatalf("open assignments = %d trunc=%v", len(view.OpenAssignments), view.Bounds.AssignmentsTruncated)
	}
	if len(view.DeadEnds) != 2 || !view.Bounds.DeadEndsTruncated {
		t.Fatalf("dead ends = %d trunc=%v", len(view.DeadEnds), view.Bounds.DeadEndsTruncated)
	}
	if view.Counts.OpenAssignments != 3 || view.Counts.Findings != 4 {
		t.Fatalf("counts = %+v", view.Counts)
	}
}

func TestTimelineToolClampsLimitAndDepth(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	tool := NewTimelineTool(tl, runID, goal)
	ctx := context.Background()

	out, err := tool.Execute(ctx, toolCall(t, `{"query":"overview"}`))
	if err != nil {
		t.Fatal(err)
	}
	var zero timelineOverviewView
	if err := json.Unmarshal([]byte(out), &zero); err != nil {
		t.Fatal(err)
	}
	if zero.Bounds.Limit != DefaultTimelineToolLimit {
		t.Fatalf("default limit = %d, want %d", zero.Bounds.Limit, DefaultTimelineToolLimit)
	}

	out, err = tool.Execute(ctx, toolCall(t, `{"query":"overview","limit":999,"depth":9}`))
	if err != nil {
		t.Fatal(err)
	}
	var capped timelineOverviewView
	if err := json.Unmarshal([]byte(out), &capped); err != nil {
		t.Fatal(err)
	}
	if capped.Bounds.Limit != MaxTimelineToolLimit {
		t.Fatalf("max limit = %d, want %d", capped.Bounds.Limit, MaxTimelineToolLimit)
	}
	if ClampTimelineToolDepth(9) != MaxTimelineToolDepth {
		t.Fatalf("depth clamp = %d", ClampTimelineToolDepth(9))
	}
}

func TestTimelineToolSearchIsBounded(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	for i := 0; i < 5; i++ {
		addToolFinding(t, tl, runID, FindingLead, "login surface", "found login", "")
	}
	tool := NewTimelineTool(tl, runID, goal)
	out, err := tool.Execute(context.Background(), toolCall(t, `{"query":"search","text":"login","limit":2}`))
	if err != nil {
		t.Fatal(err)
	}
	var result ConsoleSearch
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatal(err)
	}
	if result.Returned != 2 || !result.Truncated || result.Totals.Findings != 5 {
		t.Fatalf("search = %+v", result)
	}
}

func TestTimelineToolErrors(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	tool := NewTimelineTool(tl, runID, goal)
	ctx := context.Background()
	cases := []struct {
		name string
		args string
		want error
	}{
		{"unknown query", `{"query":"dump-everything"}`, ErrInvalid},
		{"get without id", `{"query":"get"}`, ErrInvalid},
		{"neighbors without id", `{"query":"neighbors"}`, ErrInvalid},
		{"search without text", `{"query":"search","text":"  "}`, ErrInvalid},
		{"unknown type", `{"query":"get","id":"x","type":"run"}`, ErrInvalid},
		{"missing record", `{"query":"get","id":"f-missing"}`, ErrNotFound},
	}
	for _, tc := range cases {
		_, err := tool.Execute(ctx, toolCall(t, tc.args))
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestTimelineToolNeighborsCap(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	finding := addToolFinding(t, tl, runID, FindingLead, "anchor", "anchor fact", "")
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		if _, err := tl.Assign(ctx, runID, AssignmentDraft{
			Target: "http://chal", Objective: "follow " + string(rune('a'+i)),
			FromFindings: []string{finding.ID},
		}); err != nil {
			t.Fatal(err)
		}
	}
	tool := NewTimelineTool(tl, runID, goal)
	out, err := tool.Execute(ctx, toolCall(t, `{"query":"neighbors","id":"`+finding.ID+`","limit":2,"depth":2}`))
	if err != nil {
		t.Fatal(err)
	}
	var view TimelineNeighborsView
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatal(err)
	}
	if view.Bounds.Limit != 2 || view.Bounds.Depth != 2 {
		t.Fatalf("bounds = %+v", view.Bounds)
	}
	if len(view.Assignments) > 2 || !view.Bounds.Truncated {
		t.Fatalf("neighbors = %d truncated=%v", len(view.Assignments), view.Bounds.Truncated)
	}
}

func TestTimelineToolGetFindingDetail(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	finding := addToolFinding(t, tl, runID, FindingLead, "anchor", "anchor fact", "long body")
	assignment, err := tl.Assign(context.Background(), runID, AssignmentDraft{
		Target: "http://chal", Objective: "use anchor", FromFindings: []string{finding.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	tool := NewTimelineTool(tl, runID, goal)
	out, err := tool.Execute(context.Background(), toolCall(t, `{"query":"get","id":"`+finding.ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	var view TimelineDetailView
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatal(err)
	}
	if view.Type != "finding" || view.Finding == nil || view.Finding.ID != finding.ID {
		t.Fatalf("detail = %+v", view)
	}
	if len(view.Dependents) != 1 || view.Dependents[0].ID != assignment.ID {
		t.Fatalf("dependents = %+v", view.Dependents)
	}
	if view.Bounds.LinkLimit != DefaultTimelineToolLimit {
		t.Fatalf("link limit = %d", view.Bounds.LinkLimit)
	}
}

func TestTimelineToolIsReadOnlyAndIgnoresSubtimeline(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	assignment, err := tl.Assign(context.Background(), runID, AssignmentDraft{Target: "http://chal", Objective: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AppendSubEvent(context.Background(), SubEvent{
		RunID: runID, AssignmentID: assignment.ID, Tool: "shell", ArgsSummary: "SECRET_SUB_ONLY",
	}); err != nil {
		t.Fatal(err)
	}
	tool := NewTimelineTool(tl, runID, goal)
	before, err := tl.List(context.Background(), runID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tool.Execute(context.Background(), toolCall(t, `{"query":"overview","limit":50}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "SECRET_SUB_ONLY") || strings.Contains(out, "subEvents") {
		t.Fatalf("overview leaked the subtimeline: %s", out)
	}
	// Reads do not append events or findings.
	after, err := tl.List(context.Background(), runID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("timeline tool wrote %d event(s)", len(after)-len(before))
	}
}
