package timeline

import (
	"context"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
)

func TestGraphFieldsAndBriefRoundTrip(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	evidence, source := addOwnedEvidence(t, tl, runID, "worker", "login form observed", "")
	finding, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "worker", Kind: FindingLead,
		Title: "login form", Summary: "login form found", Detail: "POST /login.php",
		FactKind: "service", Data: map[string]string{"port": "80"},
		Target: "http://chal/login.php", Body: "POST /login.php",
		EvidenceIDs: []string{evidence.ID}, SourceAssignmentID: source.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if finding.Summary != "login form found" || finding.Detail != "POST /login.php" || finding.FactKind != "service" {
		t.Fatalf("finding fields = %+v", finding)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "http://chal", Objective: "probe login", Role: "scout",
		FromFindings: []string{finding.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if assignment.Role != "scout" || len(assignment.FromFindings) != 1 || assignment.FromFindings[0] != finding.ID {
		t.Fatalf("assignment = %+v", assignment)
	}
	if _, ok, err := tl.ClaimAssignment(ctx, runID, "w"); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if err := tl.LinkAssignmentFact(ctx, assignment.ID, "w", finding.ID); err != nil {
		t.Fatal(err)
	}
	if err := tl.CompleteAssignment(ctx, assignment.ID, "w", "done"); err != nil {
		t.Fatal(err)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil {
		t.Fatal(err)
	}
	foundDone := false
	for _, item := range done {
		if item.ID == assignment.ID {
			foundDone = item.ToFinding == finding.ID
		}
	}
	if !foundDone {
		t.Fatalf("done = %+v, %v", done, err)
	}
	brief, err := BuildBrief(ctx, tl, runID, "verify login")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(brief.Confirmed, finding.ID) || brief.Next != "verify login" {
		t.Fatalf("brief = %+v", brief)
	}
	saved, err := tl.SaveBrief(ctx, brief)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := tl.Brief(ctx, runID)
	if err != nil || loaded.Revision != saved.Revision || loaded.Next != "verify login" {
		t.Fatalf("loaded = %+v, %v", loaded, err)
	}
}

func TestWorkerLinksPrimaryFact(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	worker := &fakeWorker{result: WorkerResult{Findings: []WorkerFinding{{
		Kind: FindingLead, Title: "lead", Summary: "summary", Detail: "detail",
		FactKind: "service", Data: map[string]string{"port": "80"},
	}}}}
	service := &WorkerService{Store: tl, Worker: worker}
	if ran, err := service.RunOnce(ctx, runID, "worker-a"); err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	if findings[0].Summary != "summary" || findings[0].Detail != "detail" || findings[0].FactKind != "service" {
		t.Fatalf("finding fields = %+v", findings[0])
	}
	if findings[0].SourceAssignmentID != assignment.ID {
		t.Fatalf("source assignment = %q, want %q", findings[0].SourceAssignmentID, assignment.ID)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(done) != 1 || done[0].ToFinding != findings[0].ID {
		t.Fatalf("done = %+v, %v", done, err)
	}
}

func TestAssignDedupesByFromFacts(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	firstEvidence, firstSource := addOwnedEvidence(t, tl, runID, "w1", "one observed", "")
	secondEvidence, secondSource := addOwnedEvidence(t, tl, runID, "w1", "two observed", "")
	first, err := tl.AddFinding(ctx, Finding{RunID: runID, Kind: FindingLead, Title: "one", Target: "t", Status: StatusOpen, EvidenceIDs: []string{firstEvidence.ID}, SourceAssignmentID: firstSource.ID})
	if err != nil {
		t.Fatal(err)
	}
	second, err := tl.AddFinding(ctx, Finding{RunID: runID, Kind: FindingLead, Title: "two", Target: "t", Status: StatusOpen, EvidenceIDs: []string{secondEvidence.ID}, SourceAssignmentID: secondSource.ID})
	if err != nil {
		t.Fatal(err)
	}
	a1, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe", FromFindings: []string{first.ID}})
	if err != nil {
		t.Fatal(err)
	}
	a2, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe", FromFindings: []string{second.ID}})
	if err != nil {
		t.Fatal(err)
	}
	a3, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe", FromFindings: []string{first.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if a1.ID == a2.ID || a1.ID != a3.ID {
		t.Fatalf("from-aware dedupe = %s / %s / %s", a1.ID, a2.ID, a3.ID)
	}
}

func TestCompactGraphPrompts(t *testing.T) {
	finding := Finding{
		ID: "f001", Kind: FindingLead, Title: "login", Summary: "login form found",
		Detail: "POST /login.php with passwd", Target: "http://chal",
	}
	dead := Finding{ID: "f002", Kind: FindingNegative, Title: "此路不通: upload", Summary: "upload rejected", Target: "http://chal"}
	plan := planInputText(PlanInput{
		Goal:     Goal{Description: "get flag"},
		Brief:    "## Frontier\n- probe login",
		Findings: []Finding{finding, dead},
		Assignments: []Assignment{{
			ID: "i001", Target: "http://chal", Objective: "probe login", Role: "solver",
			FromFindings: []string{"f001"}, Status: AssignmentPending,
		}},
	})
	for _, want := range []string{"## Campaign brief", "## Confirmed facts", "f001", "## Dead ends", "f002", "## Open intents", "from f001"} {
		if !strings.Contains(plan, want) {
			t.Fatalf("planner prompt missing %q:\n%s", want, plan)
		}
	}
	worker := workerInputText(WorkerInput{
		Goal:       Goal{Description: "get flag"},
		Brief:      "brief text",
		Assignment: Assignment{Target: "http://chal", Objective: "probe login", Role: "solver", FromFindings: []string{"f001"}},
		Findings:   []Finding{finding},
	})
	for _, want := range []string{"## Campaign brief", "From facts: f001", "POST /login.php with passwd"} {
		if !strings.Contains(worker, want) {
			t.Fatalf("worker prompt missing %q:\n%s", want, worker)
		}
	}
}

func TestOrchestratorValidatesFromFacts(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	evidence, source := addOwnedEvidence(t, tl, runID, "w1", "observed", "")
	finding, err := tl.AddFinding(ctx, Finding{RunID: runID, Kind: FindingLead, Title: "lead", Target: "t", Status: StatusOpen, EvidenceIDs: []string{evidence.ID}, SourceAssignmentID: source.ID})
	if err != nil {
		t.Fatal(err)
	}
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{
		Target: "t", Objective: "probe", FromFindings: []string{finding.ID, "missing"},
	}}}}
	orch := &Orchestrator{Store: tl, Planner: planner}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	pending, err := tl.Assignments(ctx, runID, AssignmentPending)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	if len(pending[0].FromFindings) != 1 || pending[0].FromFindings[0] != finding.ID {
		t.Fatalf("from = %+v", pending[0].FromFindings)
	}
}

func TestAssignFromOrderAndRestart(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	e1, s1 := addOwnedEvidence(t, tl, runID, "w1", "one", "")
	e2, s2 := addOwnedEvidence(t, tl, runID, "w1", "two", "")
	f1, err := tl.AddFinding(ctx, Finding{RunID: runID, Kind: FindingLead, Title: "one", Target: "t", Status: StatusOpen, EvidenceIDs: []string{e1.ID}, SourceAssignmentID: s1.ID})
	if err != nil {
		t.Fatal(err)
	}
	f2, err := tl.AddFinding(ctx, Finding{RunID: runID, Kind: FindingLead, Title: "two", Target: "t", Status: StatusOpen, EvidenceIDs: []string{e2.ID}, SourceAssignmentID: s2.ID})
	if err != nil {
		t.Fatal(err)
	}
	a1, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe", FromFindings: []string{f1.ID, f2.ID}})
	if err != nil {
		t.Fatal(err)
	}
	a2, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "probe", FromFindings: []string{f2.ID, f1.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if a1.ID != a2.ID {
		t.Fatalf("reordered from made a duplicate: %s / %s", a1.ID, a2.ID)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "other", FromFindings: []string{f1.ID}}); err != nil {
		t.Fatal(err)
	}
	tl2, err := New(tl.st)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := tl2.Assignments(ctx, runID, AssignmentPending)
	if err != nil || len(pending) != 2 {
		t.Fatalf("restart collapsed distinct intents: %+v, %v", pending, err)
	}
}

func TestEvidenceOnlyProducesFact(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "observe"}); err != nil {
		t.Fatal(err)
	}
	service := &WorkerService{Store: tl, Worker: &fakeWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "t", Summary: "observed 200", Body: "raw"}},
	}}}
	if _, err := service.RunOnce(ctx, runID, "w"); err != nil {
		t.Fatal(err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 1 || findings[0].Kind != FindingLead {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(done) != 1 || done[0].ToFinding != findings[0].ID {
		t.Fatalf("done = %+v, %v", done, err)
	}
}

func TestEnsureSchemaBackfillsLegacyFindingFields(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.DB.Exec(`CREATE TABLE timeline_findings (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		id TEXT NOT NULL UNIQUE,
		run_id TEXT NOT NULL,
		ts TEXT NOT NULL,
		actor TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL,
		title TEXT NOT NULL,
		target TEXT NOT NULL DEFAULT '',
		body TEXT NOT NULL DEFAULT '',
		evidence_ids TEXT NOT NULL DEFAULT '[]',
		status TEXT NOT NULL DEFAULT 'open'
	)`); err != nil {
		t.Fatal(err)
	}
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO timeline_findings
		(id, run_id, ts, actor, kind, title, target, body, evidence_ids, status)
		VALUES ('finding-legacy', ?, '2026-01-01T00:00:00Z', 'worker', 'lead', 'old lead', 't', 'legacy body', '[]', 'open')`,
		run.ID); err != nil {
		t.Fatal(err)
	}
	tl, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := tl.Findings(context.Background(), run.ID, 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	if findings[0].Summary != "legacy body" || findings[0].Detail != "legacy body" || findings[0].FactKind != "lead" {
		t.Fatalf("backfill = %+v", findings[0])
	}
}

func TestServiceSavesBriefAfterPlan(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	markBootstrapDone(t, tl, runID)
	planner := &scriptedPlanner{plans: []Plan{
		{Assignments: []AssignmentDraft{{Target: "t", Objective: "probe"}}, Note: "next: probe"},
		{GoalAchieved: true, GoalSummary: "done"},
	}}
	worker := &fakeWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "t", Summary: "observed", Body: "raw"}},
	}}
	service := &Service{
		Store:        tl,
		Orchestrator: &Orchestrator{Store: tl, Planner: planner, MaxAssignments: 1},
		Workers:      &WorkerService{Store: tl, Worker: worker},
	}
	if _, _, err := service.Run(ctx, runID, "w"); err != nil {
		t.Fatal(err)
	}
	brief, err := tl.Brief(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if brief.Next != "next: probe" || brief.Revision < 1 {
		t.Fatalf("brief = %+v", brief)
	}
}
