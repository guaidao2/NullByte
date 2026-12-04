package timeline

import (
	"context"
	"strings"
	"testing"
)

func TestTimelineHashChainLinksEveryNewEvent(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "goal", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "o"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Kind: FindingLead, Title: "a lead", Target: "t", Body: "observed",
	}); err != nil {
		t.Fatal(err)
	}
	events, err := tl.List(ctx, runID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) < 3 {
		t.Fatalf("events = %d", len(events))
	}
	for i, event := range events {
		if len(event.Hash) != 64 {
			t.Fatalf("event %d hash = %q, want sha256", i, event.Hash)
		}
		if i > 0 && event.PrevHash != events[i-1].Hash {
			t.Fatalf("event %d prevHash = %q, want %q", i, event.PrevHash, events[i-1].Hash)
		}
	}
	if err := tl.VerifyHashChain(ctx, runID); err != nil {
		t.Fatalf("verify: %v", err)
	}
}

func TestTimelineHashChainDetectsTampering(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	event, err := tl.Append(ctx, Event{RunID: runID, Actor: "test", Kind: EventMessage, Body: "original"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Append(ctx, Event{RunID: runID, Actor: "test", Kind: EventMessage, Body: "later"}); err != nil {
		t.Fatal(err)
	}
	if err := tl.VerifyHashChain(ctx, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.st.DB.Exec(`UPDATE timeline_events SET body='tampered' WHERE id=?`, event.ID); err != nil {
		t.Fatal(err)
	}
	err = tl.VerifyHashChain(ctx, runID)
	if err == nil || !strings.Contains(err.Error(), "hash mismatch") {
		t.Fatalf("verify after tamper = %v", err)
	}
}

func TestTimelineHashChainToleratesLegacyRowsOnlyBeforeChain(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	// Simulate a pre-chain row, then a new hashed row that links past it.
	if _, err := tl.st.DB.Exec(`INSERT INTO timeline_events
		(id, run_id, ts, actor, kind, target, summary, body, evidence_ids, finding_id, hash, prev_hash)
		VALUES ('legacy-1', ?, '2026-01-01T00:00:00Z', 'old', 'message', '', '', 'legacy', '[]', '', '', '')`,
		runID); err != nil {
		t.Fatal(err)
	}
	first, err := tl.Append(ctx, Event{RunID: runID, Actor: "test", Kind: EventMessage, Body: "new"})
	if err != nil {
		t.Fatal(err)
	}
	if first.PrevHash != "" {
		t.Fatalf("first hashed event prevHash = %q, want empty (legacy skipped)", first.PrevHash)
	}
	if err := tl.VerifyHashChain(ctx, runID); err != nil {
		t.Fatalf("verify: %v", err)
	}
	// An unhashed row after the chain started is corruption, not legacy.
	if _, err := tl.st.DB.Exec(`INSERT INTO timeline_events
		(id, run_id, ts, actor, kind, target, summary, body, evidence_ids, finding_id, hash, prev_hash)
		VALUES ('legacy-2', ?, '2026-01-01T00:00:01Z', 'old', 'message', '', '', 'late legacy', '[]', '', '', '')`,
		runID); err != nil {
		t.Fatal(err)
	}
	if err := tl.VerifyHashChain(ctx, runID); err == nil {
		t.Fatal("unhashed event after the chain started should be rejected")
	}
}
