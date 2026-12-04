package timeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
)

type scriptedPlanner struct {
	plans  []Plan
	calls  int
	inputs []PlanInput
}

func (p *scriptedPlanner) Plan(_ context.Context, input PlanInput) (Plan, error) {
	p.inputs = append(p.inputs, input)
	index := p.calls
	p.calls++
	if index >= len(p.plans) {
		return Plan{GoalAchieved: true, GoalSummary: "done"}, nil
	}
	return p.plans[index], nil
}

// markBootstrapDone isolates tests that exercise the planner from the new
// discovery phase. Bootstrap itself is covered by its own test.
func markBootstrapDone(t *testing.T, tl *Store, runID string) {
	t.Helper()
	if _, err := tl.Append(context.Background(), Event{
		RunID: runID, Actor: "test", Kind: EventBootstrapDone, Summary: "test bootstrap",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestServiceRunContinuesUntilGoal(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "produce a verified result", "evidence is reproducible"); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &scriptedPlanner{plans: []Plan{
		{Assignments: []AssignmentDraft{{Target: "dataset-a", Objective: "inspect the input"}}},
		{GoalAchieved: true, GoalSummary: "verified"},
	}}
	worker := &fakeWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "dataset-a", Summary: "observed", Body: "raw observation"}},
	}}
	service := &Service{
		Store: tl,
		Orchestrator: &Orchestrator{
			Store: tl, Planner: planner, MaxAssignments: 3,
		},
		Workers: &WorkerService{Store: tl, Worker: worker},
	}
	plans, ran, err := service.Run(ctx, runID, "svc-worker")
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 2 || ran != 1 {
		t.Fatalf("plans=%d ran=%d, want 2/1", len(plans), ran)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(done) != 1 {
		t.Fatalf("done assignments = %+v, %v", done, err)
	}
	evidence, err := tl.List(ctx, runID, Filter{Kinds: []string{EventEvidence}})
	if err != nil || len(evidence) != 1 {
		t.Fatalf("evidence = %+v, %v", evidence, err)
	}
}

func TestRunStopsWhenGoalAlreadyAchieved(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AchieveGoal(ctx, runID, "orchestrator", "done"); err != nil {
		t.Fatal(err)
	}
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "should not run"}}}}
	worker := &fakeWorker{}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	plans, ran, err := service.Run(ctx, runID, "w")
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 0 || ran != 0 || planner.calls != 0 || worker.calls != 0 {
		t.Fatalf("achieved goal should stop immediately: plans=%d ran=%d planner=%d worker=%d",
			len(plans), ran, planner.calls, worker.calls)
	}
}

func TestRunStopsMidLoopWhenGoalBecomesAchieved(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "step"}}}}
	worker := &goalAchievingWorker{tl: tl, runID: runID}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	if _, _, err := service.Run(ctx, runID, "w"); err != nil {
		t.Fatal(err)
	}
	if planner.calls != 1 || worker.calls != 1 {
		t.Fatalf("should stop after the goal is achieved mid-loop: planner=%d worker=%d", planner.calls, worker.calls)
	}
}

func TestRunHasNoTurnCap(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "reach the goal after many steps", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	plans := make([]Plan, 12)
	for i := range plans {
		plans[i] = Plan{Assignments: []AssignmentDraft{{
			Target: "dataset", Objective: fmt.Sprintf("step-%02d", i+1),
		}}}
	}
	planner := &scriptedPlanner{plans: plans}
	worker := &fakeWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "dataset", Summary: "observed", Body: "raw"}},
	}}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 1},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	gotPlans, ran, err := service.Run(ctx, runID, "w")
	if err != nil {
		t.Fatal(err)
	}
	if ran != 12 || len(gotPlans) != 13 {
		t.Fatalf("run stopped at the old cap: plans=%d ran=%d, want 13/12", len(gotPlans), ran)
	}
}

func TestBootstrapCompletesBeforePlanner(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	planner := &scriptedPlanner{plans: []Plan{
		{Assignments: []AssignmentDraft{{Target: "http://chal", Objective: "solve the challenge"}}},
		{GoalAchieved: true, GoalSummary: "done"},
	}}
	worker := &phaseRecordingWorker{}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 1},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	if _, _, err := service.Run(ctx, runID, "svc"); err != nil {
		t.Fatal(err)
	}
	if len(worker.phases) == 0 || worker.phases[0] != AssignmentPhaseBootstrap {
		t.Fatalf("first assignment phase = %v, want bootstrap", worker.phases)
	}
	if len(planner.inputs) == 0 {
		t.Fatal("planner was never called after bootstrap")
	}
	if !planInputHasKind(planner.inputs[0], EventBootstrapDone) {
		t.Fatal("planner ran before the bootstrap completion was on the timeline")
	}
	done, err := tl.List(ctx, runID, Filter{Kinds: []string{EventBootstrapDone}})
	if err != nil || len(done) != 1 {
		t.Fatalf("bootstrap_completed events = %+v, %v", done, err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, finding := range findings {
		if finding.Title != "premature result" {
			continue
		}
		found = true
		if finding.Kind != FindingResult {
			t.Fatalf("bootstrap result finding = %q, want result", finding.Kind)
		}
	}
	if !found {
		t.Fatalf("bootstrap finding missing: %+v", findings)
	}
}

// phaseRecordingWorker claims the bootstrap assignment first and tries to
// report a solved result from it.
type phaseRecordingWorker struct {
	phases []string
}

func (w *phaseRecordingWorker) Run(_ context.Context, input WorkerInput) (WorkerResult, error) {
	w.phases = append(w.phases, input.Assignment.Phase)
	if input.Assignment.Phase == AssignmentPhaseBootstrap {
		return WorkerResult{Findings: []WorkerFinding{{
			Kind: FindingResult, Title: "premature result", Target: input.Assignment.Target,
		}}}, nil
	}
	return WorkerResult{}, nil
}

func planInputHasKind(input PlanInput, kind string) bool {
	for _, event := range input.Events {
		if event.Kind == kind {
			return true
		}
	}
	return false
}

func TestReasonDedupAfterNoOp(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "wait for material change", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &fakePlanner{plan: Plan{Note: "nothing material to do"}}
	worker := &fakeWorker{}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	for round := 0; round < 2; round++ {
		if _, _, err := service.Run(ctx, runID, "svc"); err != nil {
			t.Fatal(err)
		}
	}
	if planner.calls != 1 {
		t.Fatalf("planner calls = %d, want 1 without material change", planner.calls)
	}
	if worker.calls != 0 {
		t.Fatalf("worker calls = %d, want 0", worker.calls)
	}
	checkpoint, err := tl.Checkpoint(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !checkpoint.BootstrapDone {
		t.Fatalf("checkpoint = %+v, want bootstrap recorded", checkpoint)
	}
	noops, err := tl.List(ctx, runID, Filter{Kinds: []string{EventPlannerNoop}})
	if err != nil || len(noops) != 1 {
		t.Fatalf("planner_noop events = %+v, %v", noops, err)
	}
}

func TestEnsureBootstrapReplaysFailedAssignment(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "inventory the scope", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "workspace", Objective: "inventory", Phase: AssignmentPhaseBootstrap,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tl.ClaimAssignment(ctx, runID, "w"); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if err := tl.FailAssignment(ctx, assignment.ID, "w", "worker died"); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: tl}
	for round := 0; round < 2; round++ {
		if err := service.ensureBootstrap(ctx, runID); err != nil {
			t.Fatal(err)
		}
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventBootstrapFailed}})
	if err != nil || len(events) != 1 {
		t.Fatalf("bootstrap_failed events = %+v, %v", events, err)
	}
	if !strings.Contains(events[0].Body, "replayed") {
		t.Fatalf("replayed failure body = %q", events[0].Body)
	}
}

func TestRunPlansAfterBootstrapFailure(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	planner := &scriptedPlanner{plans: []Plan{
		{Assignments: []AssignmentDraft{{Target: "http://chal", Objective: "solve it"}}},
		{GoalAchieved: true, GoalSummary: "done"},
	}}
	worker := &failingBootstrapWorker{}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 1},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	if _, _, err := service.Run(ctx, runID, "svc"); err != nil {
		t.Fatal(err)
	}
	if planner.calls == 0 || !planInputHasKind(planner.inputs[0], EventBootstrapFailed) {
		t.Fatalf("planner did not see the failed bootstrap: calls=%d", planner.calls)
	}
	if len(worker.phases) < 2 || worker.phases[1] != AssignmentPhaseSolve {
		t.Fatalf("phases = %v, want bootstrap then solve", worker.phases)
	}
}

type failingBootstrapWorker struct {
	phases []string
}

func (w *failingBootstrapWorker) Run(_ context.Context, input WorkerInput) (WorkerResult, error) {
	w.phases = append(w.phases, input.Assignment.Phase)
	if input.Assignment.Phase == AssignmentPhaseBootstrap {
		return WorkerResult{}, errors.New("bootstrap timed out")
	}
	return WorkerResult{}, nil
}

type flakyPlanner struct {
	failures int
	calls    int
	plan     Plan
}

func (p *flakyPlanner) Plan(context.Context, PlanInput) (Plan, error) {
	p.calls++
	if p.calls <= p.failures {
		return Plan{}, errors.New("timeline: invalid plan JSON: no JSON object found")
	}
	return p.plan, nil
}

func TestServicePlannerFailureRecordedOnce(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &flakyPlanner{failures: 10}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner},
		Workers:      &WorkerService{Store: tl, Worker: &fakeWorker{}},
	}
	if _, _, err := service.Run(ctx, runID, "svc"); err == nil {
		t.Fatal("a persistently broken planner must surface an error")
	}
	failed, err := tl.List(ctx, runID, Filter{Kinds: []string{EventPlannerFailed}})
	if err != nil || len(failed) != 1 {
		t.Fatalf("planner_failed events = %+v, %v", failed, err)
	}
}

func TestRunStopsWhenPlannerRepeatsCompletedAssignment(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "finish once", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{
		Target: "same", Objective: "same step",
	}}}}
	worker := &fakeWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "same", Summary: "observed", Body: "raw"}},
	}}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 1},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	plans, ran, err := service.Run(ctx, runID, "w")
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 2 || ran != 1 {
		t.Fatalf("repeated completed work must stop: plans=%d ran=%d", len(plans), ran)
	}
}

func TestRunStopsOnCanceledContext(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{Target: "t", Objective: "never"}}}}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner},
		Workers:      &WorkerService{Store: tl, Worker: &fakeWorker{}},
	}
	if _, _, err := service.Run(ctx, runID, "w"); err == nil {
		t.Fatal("a canceled context must stop the run")
	}
	if planner.calls != 0 {
		t.Fatalf("planner called after cancellation: %d", planner.calls)
	}
}

type goalAchievingWorker struct {
	tl    *Store
	runID string
	calls int
}

func (w *goalAchievingWorker) Run(ctx context.Context, _ WorkerInput) (WorkerResult, error) {
	w.calls++
	if _, err := w.tl.AchieveGoal(ctx, w.runID, "worker", "done"); err != nil && !errors.Is(err, ErrConflict) {
		return WorkerResult{}, err
	}
	return WorkerResult{}, nil
}

// The origin event must survive repeated snapshot loads and concurrent readers.
func TestEnsureGoalSeedsOriginOnce(t *testing.T) {
	tl, runID := newTimeline(t)
	run := store.Run{ID: runID, Target: "http://example", Objective: "find it", Scope: "/work/challenge"}
	for i := 0; i < 2; i++ {
		if _, err := EnsureGoalForRun(context.Background(), tl, run); err != nil {
			t.Fatal(err)
		}
	}
	events, err := tl.List(context.Background(), runID, Filter{Kinds: []string{EventRunStarted}})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("origin events = %d, want 1", len(events))
	}
	if !strings.Contains(events[0].Body, "/work/challenge") {
		t.Fatalf("origin body = %q", events[0].Body)
	}
}
