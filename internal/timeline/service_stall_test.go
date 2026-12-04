package timeline

import (
	"context"
	"testing"
	"time"
)

// alwaysPlanner proposes the same assignment every round.
type alwaysPlanner struct {
	draft AssignmentDraft
}

func (p alwaysPlanner) Plan(context.Context, PlanInput) (Plan, error) {
	return Plan{Assignments: []AssignmentDraft{p.draft}}, nil
}

// A worker that fails without leaving a fact must not silently end the run and
// must not be killed by a handler-side step budget. The scheduler reports the
// stall (so the commander can decide) and keeps running until the external
// context/deadline ends it.
func TestRunReportsStallWithoutStopping(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	service := &Service{
		Store: tl,
		Orchestrator: &Orchestrator{
			Store: tl, MaxAssignments: 2, MaxEvents: 50,
			Planner: alwaysPlanner{draft: AssignmentDraft{Target: "workspace", Objective: "probe"}},
		},
		Workers:    &WorkerService{Store: tl, Worker: &processFailureWorker{}},
		MaxWorkers: 1,
	}
	_, ran, err := service.Run(ctx, runID, "w")
	if err == nil {
		t.Fatal("expected the run to stop only when the external context ended")
	}
	if service.LastStall != "" {
		t.Fatalf("a stall report must not be recorded as a terminal stop: %q", service.LastStall)
	}
	if ran == 0 {
		t.Fatal("expected at least one worker round")
	}
	events, err := tl.List(context.Background(), runID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	reported := false
	for _, event := range events {
		if event.Summary == "stalled report" {
			reported = true
		}
	}
	if !reported {
		t.Fatal("expected a stalled report instead of an automatic stop")
	}
	goal, err := tl.Goal(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if goal.Status != GoalOpen {
		t.Fatalf("goal = %+v, want still open", goal)
	}
	// Every attempt failed for infrastructure reasons, so no negative fact may
	// have been invented along the way.
	findings, err := tl.Findings(context.Background(), runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		if finding.Kind == FindingNegative {
			t.Fatalf("an infrastructure failure minted a negative fact: %+v", finding)
		}
	}
}
