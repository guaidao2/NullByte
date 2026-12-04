package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

func seedConsoleRun(t *testing.T, srv *Server, runID string) (timeline.Finding, timeline.Assignment) {
	t.Helper()
	ctx := context.Background()
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tstore.EnsureGoal(ctx, runID, "get the flag", "flag present"); err != nil {
		t.Fatal(err)
	}
	// Evidence ownership is assignment-based: the seed lead must come from a
	// real (and closed) source assignment so it stays a verified from-fact.
	source, err := tstore.Assign(ctx, runID, timeline.AssignmentDraft{
		Target: "http://chal", Objective: "collect initial evidence",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimedSource, ok, err := tstore.ClaimAssignment(ctx, runID, "worker-a")
	if err != nil || !ok {
		t.Fatalf("claim source assignment = %v, %v", ok, err)
	}
	if err := tstore.CompleteAssignment(ctx, claimedSource.ID, "worker-a", "evidence collected"); err != nil {
		t.Fatal(err)
	}
	evidence, err := tstore.Append(ctx, timeline.Event{
		ID: "event-ev-" + runID, RunID: runID, Kind: timeline.EventEvidence, Actor: "worker-a",
		AssignmentID: source.ID, Summary: "nmap output", Body: "80/tcp open",
	})
	if err != nil {
		t.Fatal(err)
	}
	lead, err := tstore.AddFinding(ctx, timeline.Finding{
		RunID: runID, Kind: timeline.FindingLead, Title: "login page", Actor: "worker-a",
		Summary: "login endpoint found", Target: "http://chal/login.php",
		EvidenceIDs: []string{evidence.ID}, SourceAssignmentID: source.ID, Status: timeline.StatusOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := tstore.AddFinding(ctx, timeline.Finding{
		RunID: runID, Kind: timeline.FindingResult, Title: "flag", Actor: "worker-b",
		Summary: "flag{api}", Status: timeline.StatusConfirmed,
	})
	if err != nil {
		t.Fatal(err)
	}
	assignment, err := tstore.Assign(ctx, runID, timeline.AssignmentDraft{
		Target: "http://chal/login.php", Objective: "probe login", FromFindings: []string{lead.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tstore.AppendGoalCandidateIfNew(ctx, timeline.Event{
		RunID: runID, Kind: timeline.EventGoalCandidate, Actor: "worker-b",
		Summary: "candidate", Body: `{"flag":"flag{api}"}`,
	}); err != nil {
		t.Fatal(err)
	}
	_ = result
	return lead, assignment
}

func TestTimelineOverviewEndpointIsBoundedAndReadOnly(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "chal.test", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	// A read before the first run must not create the goal row.
	status, body := request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline/overview?events=1", nil)
	if status != http.StatusOK {
		t.Fatalf("overview: %d %s", status, body)
	}
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tstore.Goal(context.Background(), run.ID); !errors.Is(err, timeline.ErrNotFound) {
		t.Fatalf("overview GET wrote a goal: %v", err)
	}
	var empty timeline.ConsoleOverview
	if err := json.Unmarshal(body, &empty); err != nil {
		t.Fatal(err)
	}
	if empty.Goal.Description != "get flag" {
		t.Fatalf("fallback goal = %+v", empty.Goal)
	}

	seedConsoleRun(t, srv, run.ID)
	status, body = request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline/overview?events=2", nil)
	if status != http.StatusOK {
		t.Fatalf("overview: %d %s", status, body)
	}
	var overview timeline.ConsoleOverview
	if err := json.Unmarshal(body, &overview); err != nil {
		t.Fatal(err)
	}
	if len(overview.RecentEvents) != 2 {
		t.Fatalf("recent events = %d, want 2", len(overview.RecentEvents))
	}
	if !overview.Bounds.EventsTruncated {
		t.Fatalf("bounds = %+v, want truncated", overview.Bounds)
	}
	if overview.Counts.Findings != 2 || overview.Counts.OpenAssignments != 1 {
		t.Fatalf("counts = %+v", overview.Counts)
	}
	if overview.RecentGoalCandidate == nil {
		t.Fatalf("goal candidate missing")
	}
}

func TestTimelineFrontierAndSearchEndpoints(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "chal.test", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	seedConsoleRun(t, srv, run.ID)
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tstore.Assign(context.Background(), run.ID, timeline.AssignmentDraft{
		Target: "http://chal/admin", Objective: "probe admin",
	}); err != nil {
		t.Fatal(err)
	}

	status, body := request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline/frontier?assignments=1&findings=1", nil)
	if status != http.StatusOK {
		t.Fatalf("frontier: %d %s", status, body)
	}
	var frontier timeline.ConsoleFrontier
	if err := json.Unmarshal(body, &frontier); err != nil {
		t.Fatal(err)
	}
	if len(frontier.Assignments) != 1 || len(frontier.Findings) != 1 {
		t.Fatalf("frontier = %+v", frontier)
	}
	if !frontier.Bounds.AssignmentsTruncated || !frontier.Bounds.FindingsTruncated {
		t.Fatalf("frontier bounds = %+v", frontier.Bounds)
	}
	if frontier.Counts.OpenAssignments != 2 || frontier.Counts.Findings != 2 {
		t.Fatalf("frontier counts = %+v", frontier.Counts)
	}

	// Search is capped and reports exact totals.
	status, body = request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline/search?q=login&limit=1", nil)
	if status != http.StatusOK {
		t.Fatalf("search: %d %s", status, body)
	}
	var search timeline.ConsoleSearch
	if err := json.Unmarshal(body, &search); err != nil {
		t.Fatal(err)
	}
	if search.Returned != 1 || !search.Truncated {
		t.Fatalf("search = %+v, want one truncated row", search)
	}
	if search.Totals.Events+search.Totals.Findings == 0 {
		t.Fatalf("search totals = %+v", search.Totals)
	}

	// Type=finding only searches findings.
	status, body = request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline/search?type=finding&kind=result&limit=10", nil)
	if status != http.StatusOK {
		t.Fatalf("search finding: %d %s", status, body)
	}
	var findingsOnly timeline.ConsoleSearch
	if err := json.Unmarshal(body, &findingsOnly); err != nil {
		t.Fatal(err)
	}
	if findingsOnly.Totals.Events != 0 || findingsOnly.Totals.Findings != 1 {
		t.Fatalf("finding search totals = %+v", findingsOnly.Totals)
	}
}

func TestTimelineGetEndpointResolvesLinks(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "chal.test", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	lead, assignment := seedConsoleRun(t, srv, run.ID)

	status, body := request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline/get?type=finding&id="+lead.ID, nil)
	if status != http.StatusOK {
		t.Fatalf("finding get: %d %s", status, body)
	}
	var findingDetail map[string]any
	if err := json.Unmarshal(body, &findingDetail); err != nil {
		t.Fatal(err)
	}
	if findingDetail["type"] != "finding" {
		t.Fatalf("detail type = %v", findingDetail["type"])
	}
	if deps, ok := findingDetail["dependents"].([]any); !ok || len(deps) != 1 {
		t.Fatalf("dependents = %v", findingDetail["dependents"])
	}
	if ev, ok := findingDetail["evidence"].([]any); !ok || len(ev) != 1 {
		t.Fatalf("evidence = %v", findingDetail["evidence"])
	}

	status, body = request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline/get?type=assignment&id="+assignment.ID, nil)
	if status != http.StatusOK {
		t.Fatalf("assignment get: %d %s", status, body)
	}
	var assignmentDetail map[string]any
	if err := json.Unmarshal(body, &assignmentDetail); err != nil {
		t.Fatal(err)
	}
	if from, ok := assignmentDetail["fromFindingsData"].([]any); !ok || len(from) != 1 {
		t.Fatalf("from findings = %v", assignmentDetail["fromFindingsData"])
	}
	if assignmentDetail["subtimeline"] == nil {
		t.Fatalf("subtimeline metadata missing: %v", assignmentDetail)
	}

	status, body = request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline/get?type=event&id=event-ev-"+run.ID, nil)
	if status != http.StatusOK {
		t.Fatalf("event get: %d %s", status, body)
	}
	var eventDetail map[string]any
	if err := json.Unmarshal(body, &eventDetail); err != nil {
		t.Fatal(err)
	}
	if related, ok := eventDetail["related"].([]any); !ok || len(related) != 1 {
		t.Fatalf("related = %v", eventDetail["related"])
	}

	if status, _ := request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline/get?type=finding&id=missing", nil); status != http.StatusNotFound {
		t.Fatalf("missing finding status = %d, want 404", status)
	}
	if status, _ := request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline/get?type=bogus&id=x", nil); status != http.StatusBadRequest {
		t.Fatalf("bogus type status = %d, want 400", status)
	}
}

func TestSubtimelineEndpointReportsRetentionAndTruncation(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Target: "chal.test", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := tstore.AppendSubEvent(context.Background(), timeline.SubEvent{
			RunID: run.ID, AssignmentID: "asg-console", Tool: "shell", HasExit: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	status, body := request(t, ts, "GET", "/api/runs/"+run.ID+"/subtimeline/asg-console?last=2", nil)
	if status != http.StatusOK {
		t.Fatalf("subtimeline: %d %s", status, body)
	}
	var payload struct {
		Events    []timeline.SubEvent `json:"events"`
		Retention int                 `json:"retention"`
		Total     int                 `json:"total"`
		Returned  int                 `json:"returned"`
		Truncated bool                `json:"truncated"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Events) != 2 || payload.Returned != 2 {
		t.Fatalf("events = %+v", payload)
	}
	if payload.Retention != timeline.DefaultSubEventRetention || payload.Total != 3 || !payload.Truncated {
		t.Fatalf("metadata = %+v", payload)
	}
}
