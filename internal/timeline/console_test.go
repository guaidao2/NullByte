package timeline

import (
	"context"
	"testing"
)

// seedConsole builds a small run with evidence, findings of every status, open
// and running assignments, and a goal candidate.
func seedConsole(t *testing.T) (*Store, string, Goal, Finding, Assignment) {
	t.Helper()
	tl, runID := newTimeline(t)
	ctx := context.Background()
	goal, err := tl.EnsureGoal(ctx, runID, "get the flag", "flag present")
	if err != nil {
		t.Fatal(err)
	}
	_, source := addOwnedEvidenceWithID(t, tl, runID, "worker-a", "event-evidence", "nmap output", "80/tcp open http")
	lead, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Kind: FindingLead, Title: "login page", Actor: "worker-a",
		Summary: "login endpoint found", Target: "http://chal/login.php",
		EvidenceIDs: []string{"event-evidence"}, SourceAssignmentID: source.ID, Status: StatusOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Kind: FindingResult, Title: "flag", Actor: "worker-b",
		Summary: "flag{console}", Target: "http://chal", Status: StatusConfirmed,
		Data: map[string]string{"flag": "flag{console}"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Kind: FindingNegative, Title: "dead end", Actor: "worker-b",
		Summary: "upload rejected", Status: StatusRejected,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "http://chal/login.php", Objective: "probe login", FromFindings: []string{lead.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "http://chal/admin", Objective: "probe admin",
	}); err != nil {
		t.Fatal(err)
	}
	running, ok, err := tl.ClaimAssignment(ctx, runID, "worker-a")
	if err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if _, _, err := tl.AppendGoalCandidateIfNew(ctx, Event{
		RunID: runID, Kind: EventGoalCandidate, Actor: "worker-b",
		Summary: "candidate flag found", Body: `{"flag":"flag{console}"}`,
	}); err != nil {
		t.Fatal(err)
	}
	return tl, runID, goal, lead, running
}

func TestConsoleOverviewIsBoundedAndCountsEverything(t *testing.T) {
	tl, runID, goal, _, _ := seedConsole(t)
	ctx := context.Background()

	overview, err := tl.Overview(ctx, runID, goal, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(overview.RecentEvents) != 1 {
		t.Fatalf("recent events = %d, want the 1-row cap", len(overview.RecentEvents))
	}
	if !overview.Bounds.EventsTruncated {
		t.Fatalf("bounds = %+v, want truncated", overview.Bounds)
	}
	if overview.Counts.Events < 6 || overview.Counts.Findings != 3 {
		t.Fatalf("counts = %+v", overview.Counts)
	}
	if overview.Counts.Evidence != 1 {
		t.Fatalf("evidence count = %d, want 1", overview.Counts.Evidence)
	}
	if overview.Counts.OpenAssignments != 2 {
		t.Fatalf("open assignments = %d, want 2", overview.Counts.OpenAssignments)
	}
	if overview.Counts.FindingsByStatus[StatusConfirmed] != 1 ||
		overview.Counts.FindingsByStatus[StatusRejected] != 1 {
		t.Fatalf("findings by status = %+v", overview.Counts.FindingsByStatus)
	}
	if len(overview.ActiveAssignments) != 1 || overview.ActiveAssignments[0].Status != AssignmentRunning {
		t.Fatalf("active assignments = %+v", overview.ActiveAssignments)
	}
	if overview.RecentGoalCandidate == nil || overview.RecentGoalCandidate.Kind != EventGoalCandidate {
		t.Fatalf("goal candidate = %+v", overview.RecentGoalCandidate)
	}
	if goal.Status != overview.Goal.Status {
		t.Fatalf("goal = %+v, want %+v", overview.Goal, goal)
	}
}

func TestConsoleFrontierGroupsAndCaps(t *testing.T) {
	tl, runID, _, _, _ := seedConsole(t)
	ctx := context.Background()

	frontier, err := tl.Frontier(ctx, runID, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(frontier.Assignments) != 1 {
		t.Fatalf("assignments = %d, want the 1-row cap", len(frontier.Assignments))
	}
	if !frontier.Bounds.AssignmentsTruncated {
		t.Fatalf("assignment bounds = %+v, want truncated", frontier.Bounds)
	}
	if len(frontier.Findings) != 1 || !frontier.Bounds.FindingsTruncated {
		t.Fatalf("findings = %d bounds = %+v", len(frontier.Findings), frontier.Bounds)
	}
	if frontier.Counts.OpenAssignments != 2 || frontier.Counts.Findings != 3 {
		t.Fatalf("counts = %+v", frontier.Counts)
	}
	for _, assignment := range frontier.Assignments {
		if assignment.Status != AssignmentRunning && assignment.Status != AssignmentPending {
			t.Fatalf("frontier leaked a settled assignment: %+v", assignment)
		}
	}
}

func TestConsoleSearchIsCappedWithExactTotals(t *testing.T) {
	tl, runID, _, _, _ := seedConsole(t)
	ctx := context.Background()

	result, err := tl.SearchTimeline(ctx, runID, SearchQuery{Text: "login", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if result.Totals.Events+result.Totals.Findings == 0 {
		t.Fatalf("search found nothing: %+v", result)
	}
	if !result.Truncated || result.Returned != 1 || len(result.Items) != 1 {
		t.Fatalf("search = %+v, want one truncated row", result)
	}

	byKind, err := tl.SearchTimeline(ctx, runID, SearchQuery{Kind: FindingResult, Type: "finding", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if byKind.Totals.Findings != 1 || byKind.Returned != 1 || byKind.Items[0].Finding == nil {
		t.Fatalf("kind search = %+v", byKind)
	}
	if byKind.Totals.Events != 0 {
		t.Fatalf("finding-only search scanned events: %+v", byKind.Totals)
	}

	byActor, err := tl.SearchTimeline(ctx, runID, SearchQuery{Actor: "worker-b", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if byActor.Returned == 0 {
		t.Fatalf("actor search found nothing")
	}
	for _, item := range byActor.Items {
		actor := ""
		if item.Event != nil {
			actor = item.Event.Actor
		}
		if item.Finding != nil {
			actor = item.Finding.Actor
		}
		if actor != "worker-b" {
			t.Fatalf("actor search returned %q", actor)
		}
	}

	byData, err := tl.SearchTimeline(ctx, runID, SearchQuery{Text: "flag{console}", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if byData.Totals.Findings == 0 {
		t.Fatalf("fact data is not searchable: %+v", byData)
	}
}

func TestConsoleGetResolvesBoundedNeighbourhood(t *testing.T) {
	tl, runID, _, lead, running := seedConsole(t)
	ctx := context.Background()

	event, err := tl.EventByID(ctx, runID, "event-evidence")
	if err != nil {
		t.Fatal(err)
	}
	finding, err := tl.FindingByID(ctx, runID, lead.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finding.Title != lead.Title || finding.Actor != "worker-a" {
		t.Fatalf("finding = %+v", finding)
	}
	provenance, err := tl.EventsForFinding(ctx, runID, lead.ID, 10)
	if err != nil || len(provenance) == 0 {
		t.Fatalf("provenance = %+v, %v", provenance, err)
	}

	evidence, err := tl.EventsByIDs(ctx, runID, []string{event.ID, "missing"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(evidence) != 1 || evidence[0].ID != event.ID {
		t.Fatalf("evidence = %+v", evidence)
	}

	related, err := tl.EventsReferencingEvidence(ctx, runID, event.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(related) != 1 {
		t.Fatalf("related = %+v, want the finding event that cites the evidence", related)
	}

	dependents, err := tl.AssignmentsUsingFinding(ctx, runID, lead.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(dependents) != 1 || dependents[0].ID != running.ID {
		t.Fatalf("dependents = %+v", dependents)
	}

	from, err := tl.FindingsByIDs(ctx, runID, dependents[0].FromFindings, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(from) != 1 || from[0].ID != lead.ID {
		t.Fatalf("from findings = %+v", from)
	}

	if _, err := tl.EventByID(ctx, runID, "nope"); err != ErrNotFound {
		t.Fatalf("missing event err = %v", err)
	}
	if _, err := tl.AssignmentByID(ctx, runID, "nope"); err != ErrNotFound {
		t.Fatalf("missing assignment err = %v", err)
	}
}

func TestConsoleEventsForAssignment(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "http://chal/login.php", Objective: "probe login",
	})
	if err != nil {
		t.Fatal(err)
	}
	finding, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Kind: FindingLead, Title: "login page",
		Summary: "login endpoint", SourceAssignmentID: assignment.ID, Status: StatusOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	events, err := tl.EventsForAssignment(ctx, runID, assignment.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	var sawAssignment, sawFinding bool
	for _, event := range events {
		if event.Kind == EventAssignment {
			sawAssignment = true
		}
		if event.Kind == EventFinding && event.FindingID == finding.ID {
			sawFinding = true
		}
	}
	if !sawAssignment || !sawFinding {
		t.Fatalf("assignment events = %+v, want lifecycle + finding provenance", events)
	}
	if len(events) > MaxDetailLinks {
		t.Fatalf("assignment events exceeded cap: %d", len(events))
	}
}
