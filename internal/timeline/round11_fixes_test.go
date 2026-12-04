package timeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// Two assignments executed sequentially by the same worker slot share an actor
// string. A legacy evidence row (no assignment_id) written by the first must
// not verify the second assignment's finding: only an explicit finding_id link
// proves ownership. This is the worker-slot-reuse case that the actor fallback
// got wrong.
func TestLegacyEvidenceCannotCrossAssignmentsOnWorkerReuse(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	a, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "first"})
	if err != nil {
		t.Fatal(err)
	}
	claimedA, ok, err := tl.ClaimAssignment(ctx, runID, "w-1")
	if err != nil || !ok || claimedA.ID != a.ID {
		t.Fatalf("claim A = %+v, %v, %v", claimedA, ok, err)
	}
	if err := tl.CompleteAssignment(ctx, a.ID, "w-1", "done"); err != nil {
		t.Fatal(err)
	}
	b, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "second"})
	if err != nil {
		t.Fatal(err)
	}
	claimedB, ok, err := tl.ClaimAssignment(ctx, runID, "w-1")
	if err != nil || !ok || claimedB.ID != b.ID {
		t.Fatalf("claim B = %+v, %v, %v", claimedB, ok, err)
	}
	if claimedA.Worker != claimedB.Worker {
		t.Fatalf("test setup expected the same worker slot: %q != %q", claimedA.Worker, claimedB.Worker)
	}

	// Legacy row: actor matches the second assignment's worker, no
	// assignment_id. Actor identity is not ownership.
	legacyA, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "w-1", Kind: EventEvidence, Target: "t",
		Summary: "A raw", Body: "flag{SECRET_FROM_A}",
	})
	if err != nil {
		t.Fatal(err)
	}
	borrowed, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w-1", Kind: FindingResult, Title: "B borrows A (legacy)",
		Target: "t", EvidenceIDs: []string{legacyA.ID}, SourceAssignmentID: b.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !borrowed.Unverified {
		t.Fatalf("legacy A evidence verified B's finding via shared worker actor: %+v", borrowed)
	}

	// A new row with an explicit assignment_id that belongs to A is still not
	// B's evidence.
	taggedA, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "w-1", Kind: EventEvidence, AssignmentID: a.ID,
		Target: "t", Summary: "A tagged raw",
	})
	if err != nil {
		t.Fatal(err)
	}
	taggedBorrowed, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w-1", Kind: FindingResult, Title: "B borrows A (tagged)",
		Target: "t", EvidenceIDs: []string{taggedA.ID}, SourceAssignmentID: b.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !taggedBorrowed.Unverified {
		t.Fatalf("A's assignment_id verified B's finding: %+v", taggedBorrowed)
	}

	// B's own evidence verifies normally.
	ownB, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "w-1", Kind: EventEvidence, AssignmentID: b.ID,
		Target: "t", Summary: "B raw",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownFinding, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w-1", Kind: FindingResult, Title: "B own evidence",
		Target: "t", EvidenceIDs: []string{ownB.ID}, SourceAssignmentID: b.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ownFinding.Unverified {
		t.Fatalf("B's own evidence did not verify: %+v", ownFinding)
	}
}

// Verification is evidence-linked, not semantic entailment: proof-shaped
// strings are surfaced as an advisory ProofNote but never decide verified.
// A plain-prose credential claim, a Data hash that does not appear literally in
// the body, and an api_key-shaped key all stay verified when the cited
// evidence is real and owned by the finding's assignment.
func TestProofStringIsAdvisoryHintNotVerificationGate(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	shell, source := addOwnedEvidence(t, tl, runID, "w1", "shell", "uid=0(root) gid=0(root)")
	mk := func(title, summary string, data map[string]string) Finding {
		t.Helper()
		finding, err := tl.AddFinding(ctx, Finding{
			RunID: runID, Actor: "w1", Kind: FindingResult, Title: title,
			Summary: summary, Target: "t", EvidenceIDs: []string{shell.ID},
			SourceAssignmentID: source.ID, Data: data,
		})
		if err != nil {
			t.Fatal(err)
		}
		return finding
	}

	prose := mk("credential dump", "admin password: hunter2", nil)
	if prose.Unverified {
		t.Fatalf("plain-prose credential claim with valid owned evidence was unverified: %+v", prose)
	}
	hashClaim := mk("file digest", "sha256 observed", map[string]string{"hash": "deadbeef"})
	if hashClaim.Unverified {
		t.Fatalf("Data hash absent from the raw body downgraded verification: %+v", hashClaim)
	}
	if hashClaim.ProofNote == "" {
		t.Fatalf("proof-shaped Data should still produce an advisory hint: %+v", hashClaim)
	}
	apiKey := mk("api key", "key observed", map[string]string{"api_key": "FAKE-API-KEY"})
	if apiKey.Unverified {
		t.Fatalf("api_key Data must not be an allowlist bypass/downgrade; verification is evidence-linked: %+v", apiKey)
	}

	// The read path stamps the same advisory hint and never upgrades or
	// downgrades verification from it.
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Finding{}
	for _, finding := range findings {
		byID[finding.ID] = finding
	}
	if byID[hashClaim.ID].Unverified || byID[hashClaim.ID].ProofMatch {
		t.Fatalf("hash claim read back wrong: %+v", byID[hashClaim.ID])
	}
	if !strings.Contains(byID[hashClaim.ID].ProofNote, "advisory") {
		t.Fatalf("hash claim lost its advisory note: %+v", byID[hashClaim.ID])
	}
}

// Large id lists must be split into fixed batches instead of one oversized IN
// clause. Exercises both evidenceFactsForFindings (one finding citing many
// evidence rows) and findingsByIDsUnbounded (many finding ids).
func TestBatchLookupsChunkLargeIDLists(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	const count = 512
	source, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "bulk evidence"})
	if err != nil {
		t.Fatal(err)
	}
	evidenceIDs := make([]string, 0, count)
	for i := 0; i < count; i++ {
		event, err := tl.Append(ctx, Event{
			RunID: runID, Actor: "w1", Kind: EventEvidence, Target: "t",
			AssignmentID: source.ID, Summary: fmt.Sprintf("observation %d", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		evidenceIDs = append(evidenceIDs, event.ID)
	}
	big, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "many evidence rows",
		Target: "t", EvidenceIDs: evidenceIDs, SourceAssignmentID: source.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if big.Unverified {
		t.Fatalf("finding with %d cited evidence rows was unverified", count)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatalf("Findings with %d evidence ids failed: %v", count, err)
	}
	if len(findings) != 1 || findings[0].Unverified {
		t.Fatalf("Findings = %+v", findings)
	}

	// Another 512 findings give findingsByIDsUnbounded more than one batch.
	ids := make([]string, 0, count)
	for i := 0; i < count; i++ {
		finding, err := tl.AddFinding(ctx, Finding{
			RunID: runID, Actor: "w1", Kind: FindingLead,
			Title: fmt.Sprintf("lead %d", i), Target: "t",
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, finding.ID)
	}
	verified, err := tl.verifiedFindingIDs(ctx, runID, ids)
	if err != nil {
		t.Fatalf("verifiedFindingIDs with %d ids failed: %v", count, err)
	}
	if len(verified) != 0 {
		t.Fatalf("unverified leads were promoted: %v", verified)
	}
}

// A message is only allowed to drop [unverified] when its evidence is adopted
// by a verified finding; a real-but-unrelated evidence id keeps the marker and
// only sets EvidenceBacked.
func TestMessageUnverifiedIsNotTheSameAsEvidenceBacked(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	adopted, source := addOwnedEvidence(t, tl, runID, "w1", "demo", "")
	unrelated, _ := addOwnedEvidence(t, tl, runID, "w1", "other", "")
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "adopts demo", Target: "t",
		EvidenceIDs: []string{adopted.ID}, SourceAssignmentID: source.ID,
	}); err != nil {
		t.Fatal(err)
	}
	backed, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w1", Kind: TeamPostServiceHit, Text: "adopted claim",
		EvidenceIDs: []string{adopted.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	unbacked, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w1", Kind: TeamPostServiceHit, Text: "unrelated claim",
		EvidenceIDs: []string{unrelated.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	messages, err := tl.Messages(ctx, runID, MessageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Message{}
	for _, message := range messages {
		byID[message.ID] = message
	}
	if byID[backed.ID].Unverified || !byID[backed.ID].EvidenceBacked {
		t.Fatalf("adopted message = %+v", byID[backed.ID])
	}
	if !byID[unbacked.ID].Unverified || !byID[unbacked.ID].EvidenceBacked {
		t.Fatalf("unrelated evidence message = %+v", byID[unbacked.ID])
	}
	if label := messagePlannerLabel(byID[unbacked.ID]); !strings.HasPrefix(label, "[unverified") {
		t.Fatalf("unrelated evidence message lost its planner marker: %q", label)
	}
}
