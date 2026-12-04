package timeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
)

// The unverified marker is one label in every prompt and every event: no
// "[unverified conclusion]" variant, and both system prompts explain what the
// marker means.
func TestUnverifiedLabelIsUniformAndExplained(t *testing.T) {
	if findingUnverifiedLabel != "[unverified] " {
		t.Fatalf("unverified label = %q", findingUnverifiedLabel)
	}
	for name, prompt := range map[string]string{
		"plannerSystem": plannerSystem,
		"workerSystem":  workerSystem,
	} {
		if strings.Contains(prompt, "unverified conclusion") {
			t.Fatalf("%s still documents the old label:\n%s", name, prompt)
		}
		if !strings.Contains(prompt, "[unverified]") {
			t.Fatalf("%s does not explain [unverified]:\n%s", name, prompt)
		}
	}

	// The same marker is used for a conclusion and for an ordinary
	// evidence-less finding.
	conclusion := markFindingUnverifiedConclusion(Finding{Kind: FindingAsset, Title: "a"})
	plain := Finding{Kind: FindingLead, Title: "b"}
	if got := findingPlannerLabel(conclusion); got != findingUnverifiedLabel {
		t.Fatalf("conclusion label = %q", got)
	}
	if got := findingPlannerLabel(plain); got != findingUnverifiedLabel {
		t.Fatalf("evidence-less label = %q", got)
	}

	tl, runID := newTimeline(t)
	ctx := context.Background()
	added, err := tl.AddFinding(ctx, Finding{RunID: runID, Kind: FindingAsset, Title: "legacy asset flag{EVENT_PREFIX}"})
	if err != nil {
		t.Fatal(err)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventFinding}})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("events = %+v", events)
	}
	if !strings.HasPrefix(events[0].Summary, findingEventUnverifiedPrefix) {
		t.Fatalf("AddFinding event summary = %q", events[0].Summary)
	}
	if !events[0].Unverified || events[0].Verification != findingVerificationUnverified {
		t.Fatalf("AddFinding event lacks derived fields: %+v", events[0])
	}
	if added.Unverified != true {
		t.Fatalf("AddFinding returned a verified finding: %+v", added)
	}
}

// A planner may read an unverified finding as a lead, but it must not become
// the structural source fact of a new assignment. A verified finding still can.
func TestUnverifiedFindingCannotBeAssignmentSource(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "capture the flag", ""); err != nil {
		t.Fatal(err)
	}
	evidence, source := addOwnedEvidence(t, tl, runID, "w1", "observed", "")
	verified, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "verified result",
		Summary: "real", Target: "t", EvidenceIDs: []string{evidence.ID}, SourceAssignmentID: source.ID, Status: StatusOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	unverified, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingAsset, Title: "unverified lead",
		Summary: "maybe flag{LEAD}", Target: "t", Status: StatusOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	planner := &fakePlanner{plan: Plan{Assignments: []AssignmentDraft{{
		Target: "t", Objective: "follow both",
		FromFindings: []string{unverified.ID, verified.ID},
	}}}}
	orch := &Orchestrator{Store: tl, Planner: planner}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	pending, err := tl.Assignments(ctx, runID, AssignmentPending)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	if len(pending[0].FromFindings) != 1 || pending[0].FromFindings[0] != verified.ID {
		t.Fatalf("unverified finding became a source fact: %+v", pending[0].FromFindings)
	}
	// The unverified lead is still visible as reference, marked as such.
	workerText := workerInputText(WorkerInput{Goal: Goal{Description: "capture the flag"}, Findings: []Finding{unverified, verified}, Assignment: pending[0]})
	assertTokenAlwaysMarked(t, "workerInputText reference", workerText, "unverified lead", "[unverified")
}

// A legacy EventFinding row has no text prefix. Every read path that returns the
// Event must derive the marker from its linked finding instead of relying on a
// data migration.
func TestLegacyEventFindingIsMarkedOnEveryEventRead(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.st.DB.Exec(`INSERT INTO timeline_findings
		(id, run_id, ts, actor, kind, title, summary, detail, fact_kind, data,
		 source_assignment_id, target, body, evidence_ids, status)
		VALUES ('finding-legacy-event', ?, ?, 'old-worker', 'asset', 'legacy asset flag{LEGACY_EVENT}',
		 'legacy summary', 'legacy detail', 'observation', '{}', '', 'http://chal', 'legacy body', '[]', 'open')`,
		runID, now()); err != nil {
		t.Fatal(err)
	}
	legacy, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "old-worker", Kind: EventFinding, Target: "http://chal",
		Summary: "legacy asset flag{LEGACY_EVENT}", Body: "legacy body",
		FindingID: "finding-legacy-event",
	})
	if err != nil {
		t.Fatal(err)
	}

	single, err := tl.EventByID(ctx, runID, legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !single.Unverified || single.Verification != findingVerificationUnverified {
		t.Fatalf("EventByID legacy event not marked: %+v", single)
	}
	// The raw read must keep the stored text: the marker belongs to the
	// presentation layer, not to the bytes the hash chain committed to.
	if strings.HasPrefix(single.Summary, findingEventUnverifiedPrefix) {
		t.Fatalf("EventByID rewrote the stored summary: %q", single.Summary)
	}
	if err := tl.VerifyHashChain(ctx, runID); err != nil {
		t.Fatalf("legacy unverified EventFinding broke the hash chain: %v", err)
	}

	search, err := tl.SearchTimeline(ctx, runID, SearchQuery{Text: "LEGACY_EVENT", Type: "event"})
	if err != nil {
		t.Fatal(err)
	}
	if len(search.Items) != 1 || search.Items[0].Event == nil {
		t.Fatalf("search items = %+v", search.Items)
	}
	if !search.Items[0].Event.Unverified {
		t.Fatalf("SearchTimeline event item not marked: %+v", search.Items[0].Event)
	}
	if strings.HasPrefix(search.Items[0].Event.Summary, findingEventUnverifiedPrefix) {
		t.Fatalf("SearchTimeline rewrote the stored summary: %q", search.Items[0].Event.Summary)
	}

	tool := NewTimelineTool(tl, runID, Goal{Description: "capture the flag"})
	for _, args := range []TimelineToolArgs{
		{Query: "get", ID: legacy.ID, Type: "event"},
		{Query: "neighbors", ID: "finding-legacy-event", Type: "finding"},
		{Query: "search", Text: "LEGACY_EVENT"},
	} {
		view, err := tool.Query(ctx, args)
		if err != nil {
			t.Fatalf("%s: %v", args.Query, err)
		}
		encoded, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(encoded), "LEGACY_EVENT") {
			t.Fatalf("%s did not return the legacy event: %s", args.Query, encoded)
		}
		if !strings.Contains(string(encoded), `"unverified":true`) {
			t.Fatalf("%s legacy event JSON lacks unverified=true: %s", args.Query, encoded)
		}
		if !strings.Contains(string(encoded), findingEventUnverifiedPrefix) {
			t.Fatalf("%s legacy event text lacks the marker: %s", args.Query, encoded)
		}
	}
}

// CapturedFlags only trusts evidence ids that resolve to real evidence events on
// the same run. A fabricated id, a cross-run id, or a non-evidence event cannot
// launder a fake flag into the captured list.
func TestCapturedFlagsRejectsBogusEvidence(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	real, err := tl.Append(ctx, Event{RunID: runID, Actor: "w1", Kind: EventEvidence, Target: "t", Summary: "observed 200", Body: "flag{REAL_EVIDENCE}"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "real",
		Summary: "flag{REAL_EVIDENCE}", Target: "t", EvidenceIDs: []string{real.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "ghost",
		Summary: "flag{GHOST_EVIDENCE}", Target: "t", EvidenceIDs: []string{"event-does-not-exist"},
	}); err != nil {
		t.Fatal(err)
	}
	// A real event that is not evidence does not count either.
	message, err := tl.Append(ctx, Event{RunID: runID, Actor: "w1", Kind: EventMessage, Target: "t", Summary: "note"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "message evidence",
		Summary: "flag{MESSAGE_EVIDENCE}", Target: "t", EvidenceIDs: []string{message.ID},
	}); err != nil {
		t.Fatal(err)
	}
	// Cross-run evidence: the id exists, but on another run.
	other, _, err := tl.st.CreateRun(store.Run{Mode: "ctf", Target: "http://other", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := tl.Append(ctx, Event{RunID: other.ID, Actor: "w2", Kind: EventEvidence, Target: "t", Summary: "foreign"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "foreign evidence",
		Summary: "flag{CROSS_RUN_EVIDENCE}", Target: "t", EvidenceIDs: []string{foreign.ID},
	}); err != nil {
		t.Fatal(err)
	}

	flags, err := tl.CapturedFlags(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(flags, ",")
	if !strings.Contains(joined, "flag{REAL_EVIDENCE}") {
		t.Fatalf("real evidence flag missing from %v", flags)
	}
	for _, unwanted := range []string{"GHOST_EVIDENCE", "MESSAGE_EVIDENCE", "CROSS_RUN_EVIDENCE"} {
		if strings.Contains(joined, unwanted) {
			t.Fatalf("bogus-evidence flag %q leaked into %v", unwanted, flags)
		}
	}
}
