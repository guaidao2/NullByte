package timeline

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// addOwnedEvidence creates one assignment, claims and completes it, then
// appends an evidence event tagged with that assignment. It exists because
// verification is now strictly evidence-linked: a finding needs a source
// assignment that actually owns its cited evidence. Tests that only care about
// the verification predicate use this helper instead of relying on an
// unattributed legacy row.
func addOwnedEvidence(t *testing.T, tl *Store, runID, worker, summary, body string) (Event, Assignment) {
	return addOwnedEvidenceWithID(t, tl, runID, worker, "", summary, body)
}

// addOwnedEvidenceWithID is addOwnedEvidence with a caller-chosen event id for
// fixtures that address the evidence row by a stable name.
//
// The source assignment is settled directly in the fixture instead of going
// through ClaimAssignment: a test may already have older pending assignments,
// and claiming would pick those instead of the row just created.
func addOwnedEvidenceWithID(t *testing.T, tl *Store, runID, worker, id, summary, body string) (Event, Assignment) {
	t.Helper()
	ctx := context.Background()
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "t", Objective: "source evidence: " + summary,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.st.DB.ExecContext(ctx,
		`UPDATE timeline_assignments SET status=?, worker=?, to_finding=? WHERE id=?`,
		AssignmentDone, worker, "", assignment.ID); err != nil {
		t.Fatal(err)
	}
	assignment.Status = AssignmentDone
	assignment.Worker = worker
	event, err := tl.Append(ctx, Event{
		ID: id, RunID: runID, Actor: worker, Kind: EventEvidence, Target: "t",
		AssignmentID: assignment.ID, Summary: summary, Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	return event, assignment
}

// readInboxEntries parses every JSON line the session has appended so far.
func readInboxEntries(t *testing.T, session *teamSession) []InboxEntry {
	t.Helper()
	raw, err := os.ReadFile(session.channel.InboxPath)
	if err != nil {
		t.Fatal(err)
	}
	var entries []InboxEntry
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry InboxEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("bad inbox line %q: %v", line, err)
		}
		entries = append(entries, entry)
	}
	return entries
}
