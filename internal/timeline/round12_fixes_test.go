package timeline

import (
	"context"
	"strings"
	"testing"
)

// A planner finding has no executing assignment, so it cannot own worker
// evidence. The orchestrator strips any model-supplied source and labels the
// finding as planner-authored; every read path returns it as an unverified
// lead, while the cited evidence row itself remains readable.
func TestPlannerFindingCannotBecomeVerified(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	evidence, source := addOwnedEvidence(t, tl, runID, "w1", "observed root", "uid=0(root)")
	planner := &fakePlanner{plan: Plan{Findings: []Finding{{
		Kind: FindingLead, Title: "planner claim",
		Summary:            "the worker's shell proves root",
		Target:             "t",
		EvidenceIDs:        []string{evidence.ID},
		SourceAssignmentID: source.ID, // spoofed worker ownership
	}}}}
	orch := &Orchestrator{Store: tl, Planner: planner}
	if _, err := orch.RunOnce(ctx, runID); err != nil {
		t.Fatal(err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 {
		t.Fatalf("findings = %+v", findings)
	}
	finding := findings[0]
	if !finding.Unverified || finding.Verification != findingVerificationUnverified {
		t.Fatalf("planner finding reads verified: %+v", finding)
	}
	if finding.SourceAssignmentID != "" {
		t.Fatalf("planner finding kept a source assignment: %q", finding.SourceAssignmentID)
	}
	if finding.Data[findingDataProvenance] != findingProvenancePlanner {
		t.Fatalf("planner provenance missing: %+v", finding.Data)
	}
	// The evidence is still readable and still belongs to the worker's
	// assignment; only the planner's claim is downgraded.
	events, err := tl.EventsByIDs(ctx, runID, []string{evidence.ID}, 10)
	if err != nil || len(events) != 1 || events[0].AssignmentID != source.ID {
		t.Fatalf("evidence display regressed: %+v, %v", events, err)
	}
}

// CapturedFlags is a display extraction over raw EventEvidence bodies only. A
// flag-shaped string in the model-written Summary is not raw observation, and
// a body flag is listed whether or not any finding cites it.
func TestCapturedFlagsScansEvidenceBodyOnly(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "w1", Kind: EventEvidence, Target: "t",
		Summary: "flag{SUMMARY_ONLY}", Body: "HTTP/1.1 200 OK",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "w1", Kind: EventEvidence, Target: "t",
		Summary: "model abstract", Body: "body shows flag{BODY_ONLY}",
	}); err != nil {
		t.Fatal(err)
	}
	flags, err := tl.CapturedFlags(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(flags, ",")
	if !strings.Contains(joined, "flag{BODY_ONLY}") {
		t.Fatalf("body flag missing: %v", flags)
	}
	if strings.Contains(joined, "SUMMARY_ONLY") {
		t.Fatalf("summary-only flag was extracted: %v", flags)
	}
}

// Messages uses a per-run cached set of evidence adopted by verified findings.
// The cache must invalidate when a new verified finding appears, otherwise a
// later inbox poll would keep showing an already-adopted message as unverified.
func TestMessagesAdoptionCacheInvalidatesOnFinding(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	evidence, source := addOwnedEvidence(t, tl, runID, "w1", "service banner", "SSH-2.0")
	if _, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w1", Kind: TeamPostServiceHit,
		Text: "ssh service reachable", EvidenceIDs: []string{evidence.ID},
	}); err != nil {
		t.Fatal(err)
	}
	messages, err := tl.Messages(ctx, runID, MessageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || !messages[0].Unverified {
		t.Fatalf("first read = %+v", messages)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "ssh reachable",
		Target: "t", EvidenceIDs: []string{evidence.ID}, SourceAssignmentID: source.ID,
	}); err != nil {
		t.Fatal(err)
	}
	messages, err = tl.Messages(ctx, runID, MessageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("messages = %+v", messages)
	}
	if !messages[0].EvidenceBacked {
		t.Fatalf("message lost evidence provenance: %+v", messages[0])
	}
	// The cache fingerprint changed with the new finding, so the message now
	// sees its evidence adopted by a verified finding.
	if messages[0].Unverified || messages[0].Verification != findingVerificationVerified {
		t.Fatalf("message adoption cache did not invalidate: %+v", messages[0])
	}
}

// Worker inbox entries carry the same unverified/evidenceBacked split as the
// planner war room, and the rendered inbox text marks a lead. AWD service_hit
// and credential messages use the same evidence-linked rule; no flag is needed.
func TestWorkerInboxMarksServiceHitAndCredentialLeads(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	evidence, _ := addOwnedEvidence(t, tl, runID, "w2", "port scan", "22/tcp open ssh")
	if _, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w2", Kind: TeamPostServiceHit,
		Text: "peer ssh is up", EvidenceIDs: []string{evidence.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w2", Kind: TeamPostCredential,
		Text: "found a login pair", EvidenceIDs: []string{evidence.ID},
	}); err != nil {
		t.Fatal(err)
	}
	messages, err := tl.Messages(ctx, runID, MessageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	session := newTestTeamSession(t, tl, runID, "w1", "a1")
	for _, message := range messages {
		session.pushInbox(ctx, message, TrustTable{})
	}
	client := newTeamClient(session.channel)
	rendered := client.drainInbox()
	if len(rendered) != 1 {
		t.Fatalf("drainInbox returned %d messages", len(rendered))
	}
	text := rendered[0].Content
	if !strings.Contains(text, findingUnverifiedLabel) {
		t.Fatalf("inbox did not mark unverified leads:\n%s", text)
	}
	if !strings.Contains(text, "peer ssh is up") || !strings.Contains(text, "found a login pair") {
		t.Fatalf("inbox lost message text:\n%s", text)
	}

	// The serialized entry carries the split for consumers that do not render
	// the text themselves.
	entries := readInboxEntries(t, session)
	if len(entries) != len(messages) {
		t.Fatalf("inbox entries = %+v", entries)
	}
	for _, entry := range entries {
		if !entry.Unverified || !entry.EvidenceBacked {
			t.Fatalf("inbox entry lost its lead marker: %+v", entry)
		}
	}
}
