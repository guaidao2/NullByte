package timeline

import (
	"context"
	"testing"
	"time"
)

type fakePlanner struct {
	plan  Plan
	input PlanInput
	calls int
}

func (f *fakePlanner) Plan(_ context.Context, input PlanInput) (Plan, error) {
	f.calls++
	f.input = input
	return f.plan, nil
}

func TestOrchestratorForcesSolvePhase(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{
		Target: "workspace", Objective: "inventory", Phase: AssignmentPhaseBootstrap,
	}}}}
	orch := &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	assignments, err := tl.Assignments(ctx, runID, AssignmentPending)
	if err != nil || len(assignments) != 1 {
		t.Fatalf("assignments = %+v, %v", assignments, err)
	}
	if assignments[0].Phase != AssignmentPhaseSolve {
		t.Fatalf("planner-authored phase = %q, want solve", assignments[0].Phase)
	}
}

func TestOrchestratorIgnoresModelHint(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	planner := &fakePlanner{plan: Plan{Findings: []Finding{{
		Kind: " HINT ", Title: "model-authored hint", Target: "workspace", Body: "ignore me",
	}}}}
	orch := &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		if finding.Kind == FindingHint {
			t.Fatalf("model-authored hint was stored: %+v", finding)
		}
	}
}

func TestOrchestratorPassesOriginScope(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "human", Kind: EventRunStarted,
		Target: "http://target", Summary: "起点", Body: "http://target",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	planner := &fakePlanner{}
	orch := &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	if planner.input.Scope != "http://target" {
		t.Fatalf("planner scope = %q", planner.input.Scope)
	}
}

func TestOrchestratorAppliesPlan(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", "flag{...}"); err != nil {
		t.Fatal(err)
	}
	planner := &fakePlanner{plan: Plan{
		Assignments: []AssignmentDraft{{Target: "http://chal", Objective: "scan the login form"}},
		Findings: []Finding{{
			Kind: FindingLead, Title: "login form", Target: "http://chal/login",
			Body: "possible SQLi", EvidenceIDs: []string{"ev-1"},
		}},
		Note: "start with the login form",
	}}
	orch := &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	if planner.calls != 1 || planner.input.Goal.RunID != runID {
		t.Fatalf("planner input = %+v", planner.input)
	}
	assignments, err := tl.Assignments(ctx, runID, AssignmentPending)
	if err != nil {
		t.Fatal(err)
	}
	if len(assignments) != 1 || assignments[0].Objective != "scan the login form" {
		t.Fatalf("assignments = %+v", assignments)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Actor != "orchestrator" {
		t.Fatalf("findings = %+v", findings)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventAssignment, EventMessage}})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) < 2 {
		t.Fatalf("timeline events = %+v", events)
	}
}

func TestOrchestratorDedupesAssignmentsAndFindings(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	planner := &fakePlanner{plan: Plan{
		Assignments: []AssignmentDraft{{Target: "http://chal", Objective: "scan"}},
		Findings:    []Finding{{Kind: FindingLead, Title: "lead", Target: "http://chal"}},
	}}
	orch := &Orchestrator{Store: tl, Planner: planner}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	assignments, _ := tl.Assignments(ctx, runID, "")
	findings, _ := tl.Findings(ctx, runID, 0)
	if len(assignments) != 1 || len(findings) != 1 {
		t.Fatalf("dedupe failed: %d assignments, %d findings", len(assignments), len(findings))
	}
}

func TestOrchestratorAchievesGoalAndReopen(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	planner := &fakePlanner{plan: Plan{GoalAchieved: true, GoalSummary: "flag confirmed"}}
	orch := &Orchestrator{Store: tl, Planner: planner}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	goal, _ := tl.Goal(ctx, runID)
	if goal.Status != GoalAchieved {
		t.Fatalf("goal = %+v", goal)
	}
	if _, err := tl.ReopenGoal(ctx, runID, "human", "flag was a decoy"); err != nil {
		t.Fatal(err)
	}
	goal, _ = tl.Goal(ctx, runID)
	if goal.Status != GoalOpen {
		t.Fatalf("reopened goal = %+v", goal)
	}
	// A new orchestrator pass after reopen can continue with new assignments.
	planner.plan = Plan{Assignments: []AssignmentDraft{{Target: "http://chal", Objective: "recheck flag"}}}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	assignments, _ := tl.Assignments(ctx, runID, AssignmentPending)
	if len(assignments) != 1 {
		t.Fatalf("post-reopen assignments = %+v", assignments)
	}
}

func TestOrchestratorDropsDanglingEvidence(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	evidence, err := tl.Append(ctx, Event{RunID: runID, Actor: "worker-a", Kind: EventEvidence, Target: "t", Summary: "observed"})
	if err != nil {
		t.Fatal(err)
	}
	planner := &fakePlanner{plan: Plan{Findings: []Finding{{
		Kind: FindingResult, Title: "result", EvidenceIDs: []string{evidence.ID, "ghost-event"},
	}}}}
	orch := &Orchestrator{Store: tl, Planner: planner}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	if len(findings[0].EvidenceIDs) != 1 || findings[0].EvidenceIDs[0] != evidence.ID {
		t.Fatalf("evidence should be filtered to real events, got %v", findings[0].EvidenceIDs)
	}
}

func TestClaimReclaimsStaleAssignment(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "thing", Objective: "inspect"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := tl.ClaimAssignment(ctx, runID, "worker-a"); !ok {
		t.Fatal("worker-a failed to claim")
	}
	old := time.Now().Add(-DefaultAssignmentLease - time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := tl.st.DB.Exec(`UPDATE timeline_assignments SET claimed_at=? WHERE id=?`, old, assignment.ID); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := tl.ClaimAssignment(ctx, runID, "worker-b")
	if err != nil || !ok || claimed.Worker != "worker-b" {
		t.Fatalf("stale claim = %+v, %v, %v", claimed, ok, err)
	}
	if err := tl.CompleteAssignment(ctx, assignment.ID, "worker-b", "done"); err != nil {
		t.Fatal(err)
	}
}

func TestClaimAndCompleteAssignment(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "scan"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "scan"})
	if err != nil || again.ID != assignment.ID {
		t.Fatalf("dedupe = %+v, %v", again, err)
	}
	claimed, ok, err := tl.ClaimAssignment(ctx, runID, "worker-a")
	if err != nil || !ok || claimed.ID != assignment.ID {
		t.Fatalf("claim = %+v, %v, %v", claimed, ok, err)
	}
	if _, ok, _ := tl.ClaimAssignment(ctx, runID, "worker-b"); ok {
		t.Fatal("second worker claimed the same assignment")
	}
	if err := tl.CompleteAssignment(ctx, assignment.ID, "worker-a", "done"); err != nil {
		t.Fatal(err)
	}
	done, _ := tl.Assignments(ctx, runID, AssignmentDone)
	if len(done) != 1 {
		t.Fatalf("done = %+v", done)
	}
}

// Infrastructure failures (crash, cancel, empty result) leave no finding on the
// assignment. They must not consume the per-objective intent cap: four flaky
// child runs would otherwise retire a direction that was never explored.
func TestIntentCapIgnoresFailuresWithoutFact(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxIntentsPerObjective+1; i++ {
		assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "probe"})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := tl.ClaimAssignment(ctx, runID, "w"); err != nil || !ok {
			t.Fatalf("claim = %v, %v", ok, err)
		}
		if err := tl.FailAssignment(ctx, assignment.ID, "w", "child crashed"); err != nil {
			t.Fatal(err)
		}
	}
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{Target: "workspace", Objective: "probe"}}}}
	orch := &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	pending, err := tl.Assignments(ctx, runID, AssignmentPending)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending = %d, want the crashed objective to be retryable", len(pending))
	}
}

// A failed attempt that did leave a fact (a reported dead end) still counts
// toward the cap, so a planner cannot rephrase the same dead end forever.
func TestIntentCapCountsFailuresWithFact(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxIntentsPerObjective; i++ {
		assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "probe"})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := tl.ClaimAssignment(ctx, runID, "w"); err != nil || !ok {
			t.Fatalf("claim = %v, %v", ok, err)
		}
		finding, err := tl.AddFinding(ctx, Finding{
			RunID: runID, Kind: FindingNegative, Title: "此路不通: probe", Target: "workspace",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := tl.LinkAssignmentFact(ctx, assignment.ID, "w", finding.ID); err != nil {
			t.Fatal(err)
		}
		if err := tl.FailAssignment(ctx, assignment.ID, "w", "dead end"); err != nil {
			t.Fatal(err)
		}
	}
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{Target: "workspace", Objective: "probe"}}}}
	orch := &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	pending, err := tl.Assignments(ctx, runID, AssignmentPending)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending = %d, want the exhausted objective blocked", len(pending))
	}
}
