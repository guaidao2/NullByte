package timeline

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

// candidateWorker returns a result finding containing a flag exactly once.
type candidateWorker struct {
	mu    sync.Mutex
	calls int
}

func (w *candidateWorker) Run(_ context.Context, input WorkerInput) (WorkerResult, error) {
	w.mu.Lock()
	w.calls++
	first := w.calls == 1
	w.mu.Unlock()
	if first {
		return WorkerResult{Findings: []WorkerFinding{{
			Kind: FindingResult, Title: "flag captured",
			Body:   "response contained flag{early_stop_works}",
			Target: input.Assignment.Target, Status: StatusConfirmed,
		}}}, nil
	}
	return WorkerResult{Findings: []WorkerFinding{{
		Kind: FindingLead, Title: "more work", Target: input.Assignment.Target,
	}}}, nil
}

type genericResultWorker struct{}

func (w *genericResultWorker) Run(_ context.Context, input WorkerInput) (WorkerResult, error) {
	return WorkerResult{Findings: []WorkerFinding{{
		Kind: FindingResult, Title: "service defended",
		Summary: "blue team held the target service",
		Body:    "availability stayed up for the whole defense window",
		Target:  input.Assignment.Target, Status: StatusConfirmed,
	}}}, nil
}

func TestCandidateFlagPatternAcceptsGenericPrefixes(t *testing.T) {
	for _, token := range []string{
		"flag{generic_case}",
		"FLAG{upper_case}",
		"flag{}",
		"alpha{identifier_prefix}",
		"prefix{generic_platform}",
		"myflag{embedded_prefix_is_fine}",
	} {
		if !containsFlag(token) {
			t.Fatal("token-shaped artifact must match the generic candidate pattern")
		}
	}
	if containsFlag(strings.Repeat("a", 1000) + "{overlong_identifier}") {
		t.Fatal("an identifier longer than 64 characters must not match")
	}
	if containsFlag("flag{" + strings.Repeat("a", 201) + "}") {
		t.Fatal("a body longer than 200 runes must not match")
	}
}

// A result finding is a candidate even when it has no flag-shaped text: AWD
// defense outcomes ("service held", "domain admin obtained") must reach the
// planner through the same wake path.
func TestGenericResultFindingBecomesGoalCandidate(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "hold the target service", "service remains available"); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "svc-a", Objective: "defend the service"}); err != nil {
		t.Fatal(err)
	}
	service := &WorkerService{Store: tl, Worker: &genericResultWorker{}}
	ran, err := service.RunOnce(ctx, runID, "worker-defense")
	if err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	candidate, err := tl.LatestGoalCandidate(ctx, runID)
	if err != nil {
		t.Fatalf("no goal candidate for a non-flag result finding: %v", err)
	}
	if candidate.Actor != "worker-defense" {
		t.Fatalf("candidate actor = %q", candidate.Actor)
	}
	var body struct {
		FindingID string `json:"findingId"`
		Flag      string `json:"flag"`
	}
	if err := json.Unmarshal([]byte(candidate.Body), &body); err != nil {
		t.Fatal(err)
	}
	if body.FindingID == "" || body.Flag != "" {
		t.Fatalf("candidate body = %q, want finding id and no flag", candidate.Body)
	}
}

func TestGoalCandidateSignalsWithoutAchieving(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", "flag is captured"); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "capture flag"}); err != nil {
		t.Fatal(err)
	}
	worker := &candidateWorker{}
	service := &WorkerService{Store: tl, Worker: worker}
	ran, err := service.RunOnce(ctx, runID, "worker-a")
	if err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	goal, err := tl.Goal(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if goal.Status == GoalAchieved {
		t.Fatal("goal_candidate must not achieve the goal by itself")
	}
	candidate, err := tl.LatestGoalCandidate(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(candidate.Summary, "flag{early_stop_works}") {
		t.Fatalf("candidate summary = %q", candidate.Summary)
	}
	var body struct {
		AssignmentID string `json:"assignmentId"`
		FindingID    string `json:"findingId"`
	}
	if err := json.Unmarshal([]byte(candidate.Body), &body); err != nil {
		t.Fatal(err)
	}
	if body.AssignmentID == "" || body.FindingID == "" {
		t.Fatalf("candidate body = %q", candidate.Body)
	}
	// The same observed flag is appended only once.
	if _, created, err := tl.AppendGoalCandidateIfNew(ctx, Event{
		RunID: runID, Actor: "worker-b", Kind: EventGoalCandidate, Summary: "duplicate",
		Body: goalCandidateBody(body.AssignmentID, body.FindingID, "flag{early_stop_works}"),
	}); err != nil || created {
		t.Fatalf("duplicate candidate created=%v err=%v", created, err)
	}
	// A different flag is a new candidate: the old "one slot per run" design
	// let a false positive consume the slot and ignore the real flag.
	if _, created, err := tl.AppendGoalCandidateIfNew(ctx, Event{
		RunID: runID, Actor: "worker-c", Kind: EventGoalCandidate, Summary: "real flag",
		Body: goalCandidateBody("a2", "f2", "flag{real_flag}"),
	}); err != nil || !created {
		t.Fatalf("distinct candidate created=%v err=%v", created, err)
	}
	candidates, err := tl.List(ctx, runID, Filter{Kinds: []string{EventGoalCandidate}})
	if err != nil || len(candidates) != 2 {
		t.Fatalf("candidates = %+v, %v; want two distinct candidates", candidates, err)
	}
}

func TestServicePlansImmediatelyAfterGoalCandidate(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", "flag is captured"); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &scriptedPlanner{plans: []Plan{
		{Assignments: []AssignmentDraft{
			{Target: "http://chal", Objective: "capture flag"},
			{Target: "http://chal", Objective: "should stay queued"},
		}},
		{GoalAchieved: true, GoalSummary: "flag verified"},
	}}
	worker := &candidateWorker{}
	service := &Service{
		Store: tl,
		Orchestrator: &Orchestrator{
			Store: tl, Planner: planner, MaxAssignments: 3,
		},
		Workers:    &WorkerService{Store: tl, Worker: worker},
		MaxWorkers: 1,
	}
	plans, ran, err := service.Run(ctx, runID, "svc-worker")
	if err != nil {
		t.Fatal(err)
	}
	if planner.calls != 2 {
		t.Fatalf("planner calls = %d, want the candidate to wake it (2)", planner.calls)
	}
	if worker.calls != 1 {
		t.Fatalf("worker calls = %d, want the second assignment to stay unclaimed", worker.calls)
	}
	if len(plans) != 2 || !plans[1].GoalAchieved {
		t.Fatalf("plans = %+v", plans)
	}
	if ran != 1 {
		t.Fatalf("ran = %d", ran)
	}
	assignments, err := tl.Assignments(ctx, runID, "")
	if err != nil {
		t.Fatal(err)
	}
	var queued, done int
	for _, assignment := range assignments {
		switch assignment.Status {
		case AssignmentPending:
			queued++
		case AssignmentDone:
			done++
		}
	}
	if done != 1 || queued != 1 {
		t.Fatalf("done=%d queued=%d assignments=%+v", done, queued, assignments)
	}
	// The planner's second input carried the candidate event.
	sawCandidate := false
	for _, event := range planner.inputs[1].Events {
		if event.Kind == EventGoalCandidate {
			sawCandidate = true
		}
	}
	if !sawCandidate {
		t.Fatal("planner did not receive the goal_candidate event")
	}
}

func TestServiceBatchPauseStopsClaiming(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{
		{Target: "http://chal", Objective: "one"},
		{Target: "http://chal", Objective: "two"},
	}}}
	worker := &candidateWorker{}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
		MaxWorkers:   1,
		BatchStopped: func() bool { return true },
	}
	plans, ran, err := service.Run(ctx, runID, "svc-worker")
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 0 || ran != 0 || worker.calls != 0 {
		t.Fatalf("paused service planned=%d ran=%d worker=%d", len(plans), ran, worker.calls)
	}
}

// twoFlagWorker returns a README-style placeholder first, then the real flag.
type twoFlagWorker struct {
	calls int
}

func (w *twoFlagWorker) Run(_ context.Context, input WorkerInput) (WorkerResult, error) {
	w.calls++
	flag := "flag{readme_placeholder}"
	if w.calls > 1 {
		flag = "flag{real_flag_after_false_positive}"
	}
	return WorkerResult{Findings: []WorkerFinding{{
		Kind: FindingResult, Title: "candidate " + flag,
		Body: flag, Target: input.Assignment.Target, Status: StatusConfirmed,
	}}}, nil
}

func TestFalsePositiveDoesNotConsumeGoalCandidateSlot(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", "flag is captured"); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &scriptedPlanner{plans: []Plan{
		{Assignments: []AssignmentDraft{
			{Target: "http://chal", Objective: "first look"},
			{Target: "http://chal", Objective: "second look"},
		}},
		{Assignments: []AssignmentDraft{
			{Target: "http://chal", Objective: "verify real flag"},
		}},
		{GoalAchieved: true, GoalSummary: "real flag verified"},
	}}
	worker := &twoFlagWorker{}
	service := &Service{
		Store: tl,
		Orchestrator: &Orchestrator{
			Store: tl, Planner: planner, MaxAssignments: 3,
		},
		Workers:    &WorkerService{Store: tl, Worker: worker},
		MaxWorkers: 1,
	}
	plans, ran, err := service.Run(ctx, runID, "svc-worker")
	if err != nil {
		t.Fatal(err)
	}
	if worker.calls != 2 {
		t.Fatalf("worker calls = %d; the real flag must still stop/awake after a false positive", worker.calls)
	}
	if planner.calls < 3 || len(plans) < 3 || !plans[len(plans)-1].GoalAchieved {
		t.Fatalf("planner calls=%d plans=%+v", planner.calls, plans)
	}
	if ran != 2 {
		t.Fatalf("ran = %d, want two stopped batches", ran)
	}
	candidates, err := tl.List(ctx, runID, Filter{Kinds: []string{EventGoalCandidate}})
	if err != nil || len(candidates) != 2 {
		t.Fatalf("candidates = %+v, %v; want placeholder + real flag", candidates, err)
	}
	if !strings.Contains(candidates[len(candidates)-1].Summary, "flag{real_flag_after_false_positive}") {
		t.Fatalf("last candidate = %+v", candidates[len(candidates)-1])
	}
}

// pauseDuringPlanPlanner flips the commander's pause during the planner call,
// which is exactly the window where pause-batch used to still run a whole batch.
type pauseDuringPlanPlanner struct {
	paused *bool
	plan   Plan
}

func (p *pauseDuringPlanPlanner) Plan(context.Context, PlanInput) (Plan, error) {
	*p.paused = true
	return p.plan, nil
}

func TestPauseBatchDuringPlanningClaimsNothing(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	paused := false
	planner := &pauseDuringPlanPlanner{paused: &paused, plan: Plan{
		Assignments: []AssignmentDraft{{Target: "http://chal", Objective: "must not run"}},
	}}
	worker := &candidateWorker{}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 3},
		Workers:      &WorkerService{Store: tl, Worker: worker},
		MaxWorkers:   2,
		BatchStopped: func() bool { return paused },
	}
	plans, ran, err := service.Run(ctx, runID, "svc-worker")
	if err != nil {
		t.Fatal(err)
	}
	if !paused {
		t.Fatal("the planner never paused the batch; test setup is wrong")
	}
	if ran != 0 || worker.calls != 0 {
		t.Fatalf("pause during planning still ran the batch: ran=%d worker=%d", ran, worker.calls)
	}
	if len(plans) != 1 {
		t.Fatalf("plans = %+v, want the planned batch to be recorded but not claimed", plans)
	}
	assignments, err := tl.Assignments(ctx, runID, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, assignment := range assignments {
		if assignment.Status == AssignmentRunning || assignment.Status == AssignmentDone {
			t.Fatalf("an assignment was claimed after pause-batch: %+v", assignment)
		}
	}
}
