package timeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/llm"
)

// assertTokenAlwaysMarked fails when token appears on a line that does not also
// carry marker. It is the per-path assertion for "an unverified finding never
// shows up as a confirmed fact".
func assertTokenAlwaysMarked(t *testing.T, path, text, token, marker string) {
	t.Helper()
	found := false
	for _, line := range strings.Split(text, "\n") {
		if !strings.Contains(line, token) {
			continue
		}
		found = true
		if !strings.Contains(line, marker) {
			t.Fatalf("%s rendered %q without %q:\n%s", path, token, marker, text)
		}
	}
	if !found {
		t.Fatalf("%s never rendered the expected token %q:\n%s", path, token, text)
	}
}

// A conclusion finding is unverified on every read path: prompts, brief,
// overview, worker source facts, war room, the timeline tool JSON and the main
// timeline EventFinding.
func TestUnverifiedFindingMarkedOnEveryReadPath(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "capture the flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "recon"}); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := tl.ClaimAssignment(ctx, runID, "w1")
	if err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	provider := &fakeProvider{responses: []llm.Response{{Content: `{
		"evidence":[],
		"findings":[
			{"kind":"asset","title":"nginx banner flag{FAKE_IN_TITLE}","summary":"goal flag{FAKE_IN_SUMMARY}","detail":"flag{FAKE_IN_DETAIL}","factKind":"flag","data":{"flag":"flag{FAKE_IN_DATA}"}},
			{"kind":"lead","title":"admin path","summary":"maybe flag{FAKE_IN_LEAD}","detail":"alpha{FAKE_IN_LEAD_DETAIL}"}
		],
		"note":"inventory only","done":false
	}`}}}
	worker := &AgentWorker{Provider: provider, Model: "test"}
	conclusion, err := worker.Conclude(ctx, WorkerInput{
		Goal:       Goal{Description: "capture the flag"},
		Assignment: claimed,
	}, "assignment soft budget exceeded")
	if err != nil {
		t.Fatal(err)
	}
	service := &WorkerService{Store: tl}
	if _, err := service.applyConcluded(ctx, runID, "w1", claimed, conclusion, "assignment soft budget exceeded"); err != nil {
		t.Fatal(err)
	}
	// A conclusion dead end is the same kind of unverified text.
	deadEnd, err := tl.AddFinding(ctx, markFindingUnverifiedConclusion(Finding{
		RunID: runID, Actor: "w1", Kind: FindingNegative,
		Title: "此路不通: upload flag{FAKE_DEAD_END}", Summary: "form rejected flag{FAKE_DEAD_SUMMARY}",
		Target: "http://chal", Status: StatusOpen, SourceAssignmentID: claimed.ID,
	}))
	if err != nil {
		t.Fatal(err)
	}
	// A real assignment that uses the conclusion as its stated source fact.
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "http://chal", Objective: "follow the unverified lead",
		FromFindings: []string{deadEnd.ID, findingsByKind(t, tl, runID, FindingAsset).ID},
	}); err != nil {
		t.Fatal(err)
	}

	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 3 {
		t.Fatalf("findings = %+v", findings)
	}
	for _, finding := range findings {
		if !finding.Unverified || finding.Verification != findingVerificationUnverified {
			t.Fatalf("conclusion finding lacks derived fields: %+v", finding)
		}
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventFinding}})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if !strings.HasPrefix(event.Summary, findingEventUnverifiedPrefix) {
			t.Fatalf("main-timeline finding event is not marked: %+v", event)
		}
		if strings.Contains(event.Body, "FAKE") && !strings.HasPrefix(event.Body, findingEventUnverifiedPrefix) {
			t.Fatalf("main-timeline finding body is not marked: %+v", event)
		}
	}

	// planner (legacy unbounded prompt)
	plannerText := planInputText(PlanInput{
		Goal: Goal{Description: "capture the flag"}, Findings: findings, Events: events,
	})
	for _, token := range []string{"FAKE_IN_TITLE", "FAKE_IN_SUMMARY", "FAKE_DEAD_END", "FAKE_DEAD_SUMMARY"} {
		assertTokenAlwaysMarked(t, "planInputText", plannerText, token, "[unverified")
	}
	brief, err := BuildBrief(ctx, tl, runID, "")
	if err != nil {
		t.Fatal(err)
	}
	assertTokenAlwaysMarked(t, "BuildBrief.Confirmed", brief.Confirmed, "FAKE_IN_TITLE", "[unverified")
	assertTokenAlwaysMarked(t, "BuildBrief.DeadEnds", brief.DeadEnds, "FAKE_DEAD_END", "[unverified")

	// planner compact overview
	tool := NewTimelineTool(tl, runID, Goal{Description: "capture the flag"})
	overviewText, err := tool.compactOverviewText(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	assertTokenAlwaysMarked(t, "compactOverviewText", overviewText, "FAKE_IN_TITLE", "[unverified")
	assertTokenAlwaysMarked(t, "compactOverviewText", overviewText, "FAKE_DEAD_END", "[unverified")

	// worker input: FromFindings source facts, other facts and timeline tail
	workerText := workerInputText(WorkerInput{
		Goal:       Goal{Description: "capture the flag"},
		Assignment: Assignment{Target: "http://chal", Objective: "follow the lead", FromFindings: []string{findings[0].ID}},
		Findings:   findings, Events: events,
	})
	for _, token := range []string{"FAKE_IN_TITLE", "FAKE_IN_SUMMARY", "FAKE_IN_DETAIL", "FAKE_DEAD_END"} {
		assertTokenAlwaysMarked(t, "workerInputText", workerText, token, "[unverified")
	}

	// war room dead ends and broadcasts
	room, err := BuildWarRoom(ctx, tl, runID, TeamConfig{})
	if err != nil {
		t.Fatal(err)
	}
	roomText := room.Text()
	assertTokenAlwaysMarked(t, "WarRoom.Text dead ends", roomText, "FAKE_DEAD_END", "[unverified")
	if _, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w1", Kind: TeamPostCredential, Visibility: VisibilityBroadcast,
		Text: "admin password is flag{FAKE_BROADCAST}",
	}); err != nil {
		t.Fatal(err)
	}
	room, err = BuildWarRoom(ctx, tl, runID, TeamConfig{})
	if err != nil {
		t.Fatal(err)
	}
	assertTokenAlwaysMarked(t, "WarRoom.Text broadcasts", room.Text(), "FAKE_BROADCAST", "[unverified")
	assertTokenAlwaysMarked(t, "WarRoom.WorkerText broadcasts", room.WorkerText(), "FAKE_BROADCAST", "[unverified")

	// timeline tool JSON: overview / frontier / get / search / neighbors
	for _, query := range []struct {
		name string
		args TimelineToolArgs
	}{
		{"overview", TimelineToolArgs{Query: "overview"}},
		{"frontier", TimelineToolArgs{Query: "frontier"}},
		{"get", TimelineToolArgs{Query: "get", ID: findings[0].ID}},
		{"search", TimelineToolArgs{Query: "search", Text: "FAKE"}},
		{"neighbors", TimelineToolArgs{Query: "neighbors", ID: assignmentUsingDB(t, tl, runID).ID}},
	} {
		view, err := tool.Query(ctx, query.args)
		if err != nil {
			t.Fatalf("%s query: %v", query.name, err)
		}
		encoded, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		raw := string(encoded)
		if !strings.Contains(raw, "FAKE") {
			continue
		}
		if !strings.Contains(raw, `"unverified":true`) {
			t.Fatalf("%s JSON carries a fake flag without unverified=true: %s", query.name, raw)
		}
		assertJSONFindingsUnverified(t, query.name, view)
	}

	// The evidence-backed path stays verified.
	evidence, source := addOwnedEvidence(t, tl, runID, "w2", "console flag{REAL}", "200 OK")
	verified, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w2", Kind: FindingResult, Title: "solved",
		Summary: "flag{REAL}", EvidenceIDs: []string{evidence.ID}, SourceAssignmentID: source.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if verified.Unverified || verified.Verification != findingVerificationVerified {
		t.Fatalf("evidence-backed finding is not verified: %+v", verified)
	}
}

// llmResponseStub keeps the literal conclusion JSON readable above.
func llmResponseStub(content string) (resp struct {
	Content string
}) {
	resp.Content = content
	return
}

func findingsByKind(t *testing.T, tl *Store, runID, kind string) Finding {
	t.Helper()
	findings, err := tl.Findings(context.Background(), runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		if finding.Kind == kind {
			return finding
		}
	}
	t.Fatalf("no finding of kind %q", kind)
	return Finding{}
}

func assignmentUsingDB(t *testing.T, tl *Store, runID string) Assignment {
	t.Helper()
	assignments, err := tl.Assignments(context.Background(), runID, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, assignment := range assignments {
		if len(assignment.FromFindings) > 0 {
			return assignment
		}
	}
	// Store.Assign now downgrades an unverified `from` fact, but this test is
	// about rendering a legacy row that already has one. Insert that shape
	// directly so the prompt/tool assertions still exercise it.
	findings, err := tl.Findings(context.Background(), runID, 0)
	if err != nil || len(findings) == 0 {
		t.Fatalf("no finding for legacy assignment: %v", err)
	}
	ts := now()
	if _, err := tl.st.DB.Exec(`INSERT INTO timeline_assignments
		(id, run_id, target, objective, objective_kind, context, phase, role,
		 from_findings, to_finding, status, worker, claimed_at, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"assign-legacy-"+runID, runID, "http://chal", "legacy unverified source", "recon", "",
		AssignmentPhaseSolve, "solver", idsJSON([]string{findings[0].ID}), "", AssignmentPending,
		"", "", ts, ts); err != nil {
		t.Fatal(err)
	}
	assignments, err = tl.Assignments(context.Background(), runID, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, assignment := range assignments {
		if len(assignment.FromFindings) > 0 {
			return assignment
		}
	}
	t.Fatalf("no assignment with from facts: %+v", assignments)
	return Assignment{}
}

func assertJSONFindingsUnverified(t *testing.T, path string, view any) {
	t.Helper()
	check := func(findings []Finding) {
		for _, finding := range findings {
			if strings.Contains(finding.Title+finding.Summary+finding.Detail, "FAKE") {
				if !finding.Unverified || finding.Verification == findingVerificationVerified {
					t.Fatalf("%s JSON finding lacks unverified fields: %+v", path, finding)
				}
			}
		}
	}
	switch typed := view.(type) {
	case timelineOverviewView:
		check(typed.RecentFindings)
		check(typed.DeadEnds)
	case timelineFrontierView:
		check(typed.Findings)
		check(typed.DeadEnds)
	case TimelineDetailView:
		if typed.Finding != nil {
			check([]Finding{*typed.Finding})
		}
	case ConsoleSearch:
		for _, item := range typed.Items {
			if item.Finding != nil {
				check([]Finding{*item.Finding})
			}
		}
	case TimelineNeighborsView:
		check(typed.Findings)
	}
}

// Legacy rows produced before the provenance marker existed have no Data
// marker at all. The generic "no evidence is unverified" rule must cover them
// on every read path without a data migration.
func TestLegacyUnverifiedFindingIsMarkedOnRead(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "capture the flag", ""); err != nil {
		t.Fatal(err)
	}
	// Simulate a finding written by an older build: no Data provenance and no
	// evidence, inserted below the current application code.
	if _, err := tl.st.DB.Exec(`INSERT INTO timeline_findings
		(id, run_id, ts, actor, kind, title, summary, detail, fact_kind, data,
		 source_assignment_id, target, body, evidence_ids, status)
		VALUES ('finding-legacy-1', ?, ?, 'old-worker', 'asset', 'old asset flag{LEGACY_FAKE}',
		 'legacy summary', 'legacy detail', 'observation', '{}', '', 'http://chal', 'legacy body', '[]', 'open')`,
		runID, now()); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.st.DB.Exec(`INSERT INTO timeline_findings
		(id, run_id, ts, actor, kind, title, summary, detail, fact_kind, data,
		 source_assignment_id, target, body, evidence_ids, status)
		VALUES ('finding-legacy-2', ?, ?, 'old-worker', 'negative', '此路不通: legacy flag{LEGACY_DEAD}',
		 'legacy dead end', '', 'negative', '{}', '', 'http://chal', '', '[]', 'open')`,
		runID, now()); err != nil {
		t.Fatal(err)
	}
	// A legacy main-timeline finding event: no summary prefix.
	if _, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "old-worker", Kind: EventFinding,
		Summary: "old asset flag{LEGACY_FAKE}", FindingID: "finding-legacy-1",
	}); err != nil {
		t.Fatal(err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 2 {
		t.Fatalf("findings = %+v", findings)
	}
	for _, finding := range findings {
		if !finding.Unverified || finding.Verification != findingVerificationUnverified {
			t.Fatalf("legacy evidence-less finding is not unverified: %+v", finding)
		}
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventFinding}})
	if err != nil {
		t.Fatal(err)
	}
	plannerText := planInputText(PlanInput{
		Goal: Goal{Description: "capture the flag"}, Findings: findings, Events: events,
	})
	assertTokenAlwaysMarked(t, "planInputText legacy", plannerText, "LEGACY_FAKE", "[unverified")

	room, err := BuildWarRoom(ctx, tl, runID, TeamConfig{})
	if err != nil {
		t.Fatal(err)
	}
	assertTokenAlwaysMarked(t, "WarRoom legacy", room.Text(), "LEGACY_DEAD", "[unverified")

	tool := NewTimelineTool(tl, runID, Goal{Description: "capture the flag"})
	for _, args := range []TimelineToolArgs{
		{Query: "overview"},
		{Query: "frontier"},
		{Query: "get", ID: "finding-legacy-1"},
		{Query: "search", Text: "LEGACY"},
	} {
		view, err := tool.Query(ctx, args)
		if err != nil {
			t.Fatalf("%s: %v", args.Query, err)
		}
		encoded, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(encoded), "LEGACY") {
			continue
		}
		if !strings.Contains(string(encoded), `"unverified":true`) {
			t.Fatalf("%s JSON lacks unverified=true: %s", args.Query, encoded)
		}
		assertJSONFindingsUnverified(t, args.Query, view)
	}
}

// Flags in an evidence-backed asset/lead are real captured flags; only
// evidence-less findings and conclusions are excluded.
func TestEvidenceBackedAssetAndLeadContributeFlags(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	evidence, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "w1", Kind: EventEvidence,
		Summary: "probe output",
		Body:    "HTTP/1.1 200 OK banner flag{ASSET_REAL} credential page flag{LEAD_REAL}",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingAsset, Title: "banner",
		Summary: "service flag{ASSET_REAL}", Target: "http://chal",
		EvidenceIDs: []string{evidence.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingLead, Title: "lead",
		Detail: "credential page flag{LEAD_REAL}", Target: "http://chal/login",
		EvidenceIDs: []string{evidence.ID},
	}); err != nil {
		t.Fatal(err)
	}
	// Not evidence-backed: must not count.
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "no evidence",
		Summary: "flag{RESULT_WITHOUT_EVIDENCE}",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, markFindingUnverifiedConclusion(Finding{
		RunID: runID, Actor: "w1", Kind: FindingAsset, Title: "conclusion",
		Summary: "flag{CONCLUSION_FAKE}", Data: map[string]string{"flag": "flag{CONCLUSION_DATA}"},
	})); err != nil {
		t.Fatal(err)
	}
	flags, err := tl.CapturedFlags(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(flags, ",")
	for _, want := range []string{"flag{ASSET_REAL}", "flag{LEAD_REAL}"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("evidence-backed flag %q missing from %v", want, flags)
		}
	}
	for _, unwanted := range []string{"RESULT_WITHOUT_EVIDENCE", "CONCLUSION_FAKE", "CONCLUSION_DATA"} {
		if strings.Contains(joined, unwanted) {
			t.Fatalf("unverified flag %q leaked into %v", unwanted, flags)
		}
	}
}

// SubEventCount must use the same private filter as SubEvents, or the console
// reports a total larger than the visible rows (a false truncation).
func TestSubEventCountExcludesPrivate(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "recon"}); err != nil {
		t.Fatal(err)
	}
	assignments, err := tl.Assignments(ctx, runID, "")
	if err != nil || len(assignments) != 1 {
		t.Fatalf("assignments = %+v, %v", assignments, err)
	}
	assignmentID := assignments[0].ID
	if _, err := tl.AppendSubEvent(ctx, SubEvent{
		RunID: runID, AssignmentID: assignmentID, Tool: "shell", ResultSummary: "visible",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AppendSubEvent(ctx, SubEvent{
		RunID: runID, AssignmentID: assignmentID, Tool: "read_private_evidence",
		ResultSummary: "PRIVATE", Private: true,
	}); err != nil {
		t.Fatal(err)
	}
	count, err := tl.SubEventCount(ctx, runID, assignmentID)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("SubEventCount = %d, want 1 (private row excluded)", count)
	}
	events, err := tl.SubEvents(ctx, runID, assignmentID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ResultSummary != "visible" {
		t.Fatalf("SubEvents = %+v", events)
	}
}

// A direct caller that passes a private SubEvent to the digest helper must not
// render it either; the store filter is not the only boundary.
func TestConcludeObservationLinesSkipPrivateRows(t *testing.T) {
	lines := concludeObservationLines([]SubEvent{
		{Tool: "read_private_evidence", ResultSummary: "PRIVATE-RAW", Private: true},
		{Tool: "shell", ResultSummary: "visible"},
	})
	if len(lines) != 1 || !strings.Contains(lines[0], "visible") {
		t.Fatalf("lines = %+v", lines)
	}
	for _, line := range lines {
		if strings.Contains(line, "PRIVATE-RAW") {
			t.Fatalf("private observation rendered: %+v", lines)
		}
	}
}
