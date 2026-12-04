package timeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
)

// newTestTeamSession builds the parent half of a team channel with scratch
// files under the test's temp dir; no poller/goroutine is started.
func newTestTeamSession(t *testing.T, tl *Store, runID, workerID, assignmentID string) *teamSession {
	t.Helper()
	dir := t.TempDir()
	inbox := filepath.Join(dir, teamInboxFileName)
	publish := filepath.Join(dir, teamPublishFileName)
	if err := os.WriteFile(inbox, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(publish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return &teamSession{
		store: tl,
		cfg: TeamConfig{
			Enabled: true, MaxPostRunes: DefaultTeamPostMaxRunes,
		}.normalized(),
		channel: &TeamChannel{
			RunID: runID, WorkerID: workerID, AssignmentID: assignmentID,
			InboxPath: inbox, PublishPath: publish,
		},
		deliveredDomains: map[string]map[string]bool{},
	}
}

// A finding is verified only when every evidence id resolves to a real
// EventEvidence event on this run. A message event, a dangling id, a cross-run
// event and another finding's event all leave the finding unverified, and no
// unverified finding can become an assignment source or contribute flags.
func TestVerificationRequiresRealEventEvidence(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	evidence, source := addOwnedEvidence(t, tl, runID, "w1", "observed 200", "flag{REAL}")
	message, err := tl.Append(ctx, Event{RunID: runID, Actor: "w1", Kind: EventMessage, Target: "t", Summary: "just a note"})
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := tl.st.CreateRun(store.Run{Mode: "ctf", Target: "http://other", Objective: "elsewhere"})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := tl.Append(ctx, Event{RunID: other.ID, Actor: "w2", Kind: EventEvidence, Target: "t", Summary: "foreign flag{OTHER_RUN}"})
	if err != nil {
		t.Fatal(err)
	}
	// A finding event is not evidence: it must not be able to verify another
	// finding by masquerading as one.
	plain, err := tl.AddFinding(ctx, Finding{RunID: runID, Kind: FindingLead, Title: "plain lead flag{PLAIN}", Target: "t"})
	if err != nil {
		t.Fatal(err)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventFinding}})
	if err != nil {
		t.Fatal(err)
	}
	var plainEventID string
	for _, event := range events {
		if event.FindingID == plain.ID {
			plainEventID = event.ID
		}
	}
	if plainEventID == "" {
		t.Fatal("plain finding event not written")
	}

	mk := func(title string, ids []string) Finding {
		t.Helper()
		finding, err := tl.AddFinding(ctx, Finding{
			RunID: runID, Actor: "w1", Kind: FindingResult, Title: title,
			Summary: "flag{" + title + "}", Target: "t", EvidenceIDs: ids,
			SourceAssignmentID: source.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return finding
	}
	real := mk("REAL", []string{evidence.ID})
	viaMessage := mk("MESSAGE_ID", []string{message.ID})
	ghost := mk("GHOST", []string{"event-missing"})
	viaCrossRun := mk("CROSS_RUN", []string{foreign.ID})
	viaFinding := mk("FINDING_AS_EVIDENCE", []string{plainEventID})

	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{real.ID: true}
	for _, finding := range findings {
		if finding.ID == plain.ID {
			continue
		}
		verified := !finding.Unverified && finding.Verification == findingVerificationVerified
		if verified != want[finding.ID] {
			t.Fatalf("finding %q verified=%v, want %v: %+v", finding.Title, verified, want[finding.ID], finding)
		}
	}

	verified, err := tl.verifiedFindingIDs(ctx, runID, []string{viaMessage.ID, ghost.ID, viaCrossRun.ID, viaFinding.ID, real.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(verified) != 1 || verified[0] != real.ID {
		t.Fatalf("verifiedFindingIDs = %+v", verified)
	}

	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "t", Objective: "follow all",
		FromFindings: []string{viaMessage.ID, ghost.ID, viaCrossRun.ID, viaFinding.ID, real.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(assignment.FromFindings) != 1 || assignment.FromFindings[0] != real.ID {
		t.Fatalf("Store.Assign kept bogus source facts: %+v", assignment.FromFindings)
	}

	flags, err := tl.CapturedFlags(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(flags, ",")
	if !strings.Contains(joined, "flag{REAL}") {
		t.Fatalf("real evidence flag missing: %v", flags)
	}
	for _, unwanted := range []string{"MESSAGE_ID", "GHOST", "CROSS_RUN", "FINDING_AS_EVIDENCE", "OTHER_RUN", "PLAIN"} {
		if strings.Contains(joined, unwanted) {
			t.Fatalf("unverified flag %q leaked into %v", unwanted, flags)
		}
	}
}

// Evidence events carry their producing assignment. Same-run evidence from a
// different assignment must not lift a worker finding to verified.
func TestEvidenceAttributionRequiresSourceAssignment(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	a, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "b"})
	if err != nil {
		t.Fatal(err)
	}
	evA, err := tl.Append(ctx, Event{RunID: runID, Actor: "w1", Kind: EventEvidence, AssignmentID: a.ID, Target: "t", Summary: "from a"})
	if err != nil {
		t.Fatal(err)
	}
	own, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "own evidence", Target: "t",
		EvidenceIDs: []string{evA.ID}, SourceAssignmentID: a.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	borrowed, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "borrowed evidence", Target: "t",
		EvidenceIDs: []string{evA.ID}, SourceAssignmentID: b.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if own.Unverified {
		t.Fatalf("same-assignment evidence is unverified: %+v", own)
	}
	if !borrowed.Unverified {
		t.Fatalf("cross-assignment evidence verified a finding: %+v", borrowed)
	}
	// A pre-upgrade evidence event has no assignment_id. A worker slot is
	// reused across assignments, so `assignment.worker == event.actor` is not
	// proof of ownership; such a row can only be attributed through an
	// explicit finding_id. Without that link the finding reads unverified even
	// though the evidence row itself is still readable.
	legacyRun := func() (*Store, string, Assignment) {
		t.Helper()
		ltl, lrun := newTimeline(t)
		if _, err := ltl.EnsureGoal(context.Background(), lrun, "get flag", ""); err != nil {
			t.Fatal(err)
		}
		assignment, err := ltl.Assign(context.Background(), lrun, AssignmentDraft{Target: "t", Objective: "legacy"})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := ltl.ClaimAssignment(context.Background(), lrun, "legacy-worker"); err != nil || !ok {
			t.Fatalf("claim = %v, %v", ok, err)
		}
		return ltl, lrun, assignment
	}
	ltl, lrun, legacyAssignment := legacyRun()
	legacyEvidence, err := ltl.Append(ctx, Event{RunID: lrun, Actor: "legacy-worker", Kind: EventEvidence, Target: "t", Summary: "legacy raw"})
	if err != nil {
		t.Fatal(err)
	}
	finding, err := ltl.AddFinding(ctx, Finding{
		RunID: lrun, Actor: "legacy-worker", Kind: FindingResult, Title: "legacy unverified", Target: "t",
		EvidenceIDs: []string{legacyEvidence.ID}, SourceAssignmentID: legacyAssignment.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !finding.Unverified {
		t.Fatalf("legacy evidence without assignment_id was attributed by worker actor: %+v", finding)
	}
	// An explicit finding_id link is the one proof of ownership a legacy row
	// can carry.
	const directFindingID = "finding-direct-legacy"
	directEvidence, err := ltl.Append(ctx, Event{
		RunID: lrun, Actor: "legacy-worker", Kind: EventEvidence, Target: "t",
		Summary: "direct raw", FindingID: directFindingID,
	})
	if err != nil {
		t.Fatal(err)
	}
	direct, err := ltl.AddFinding(ctx, Finding{
		ID: directFindingID, RunID: lrun, Actor: "legacy-worker", Kind: FindingResult,
		Title: "direct link", Target: "t",
		EvidenceIDs: []string{directEvidence.ID}, SourceAssignmentID: legacyAssignment.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if direct.Unverified {
		t.Fatalf("explicit finding_id attribution was not honored: %+v", direct)
	}
}

// The stored EventFinding text is never rewritten on read; display layers add
// the marker, and the hash chain still verifies the raw rows.
func TestLegacyUnverifiedEventStaysRawAndChainVerifies(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.st.DB.Exec(`INSERT INTO timeline_findings
		(id, run_id, ts, actor, kind, title, summary, detail, fact_kind, data,
		 source_assignment_id, target, body, evidence_ids, status)
		VALUES ('finding-legacy-raw', ?, ?, 'old-worker', 'asset', 'legacy raw',
		 'legacy summary', 'legacy detail', 'observation', '{}', '', 't', 'legacy body', '[]', 'open')`,
		runID, now()); err != nil {
		t.Fatal(err)
	}
	legacy, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "old-worker", Kind: EventFinding, Target: "t",
		Summary: "legacy summary", Body: "legacy body", FindingID: "finding-legacy-raw",
	})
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
	if events[0].Summary != legacy.Summary || events[0].Body != legacy.Body {
		t.Fatalf("read path rewrote the stored text: %+v", events[0])
	}
	if !events[0].Unverified {
		t.Fatalf("legacy event not derived as unverified: %+v", events[0])
	}
	shown := DisplayEvent(events[0])
	if !strings.HasPrefix(shown.Summary, findingEventUnverifiedPrefix) {
		t.Fatalf("display summary = %q", shown.Summary)
	}
	if !strings.HasPrefix(shown.Body, findingEventUnverifiedBodyLabel) {
		t.Fatalf("display body = %q", shown.Body)
	}
	if err := tl.VerifyHashChain(ctx, runID); err != nil {
		t.Fatalf("VerifyHashChain = %v", err)
	}
	// Snapshot takes the raw+verify path too; a legacy unverified event must
	// not look like tampering to the console.
	snapshot, chainErr, err := tl.SnapshotEvents(ctx, runID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if chainErr != nil {
		t.Fatalf("SnapshotEvents chain error = %v", chainErr)
	}
	if len(snapshot) != 1 || !snapshot[0].Unverified {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

// A message's evidence is validated with the same rule as a finding: citing a
// message or finding event leaves it unverified in the planner view.
func TestMessageEvidenceRequiresEvidenceEvent(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	evidence, source := addOwnedEvidence(t, tl, runID, "w1", "raw 200", "")
	uncorroborated, _ := addOwnedEvidence(t, tl, runID, "w1", "raw 404", "")
	messageEvent, err := tl.Append(ctx, Event{RunID: runID, Actor: "w1", Kind: EventMessage, Target: "t", Summary: "a chat line"})
	if err != nil {
		t.Fatal(err)
	}
	// A verified finding adopts the first evidence row. Only messages whose
	// ids are covered by that verified finding lose the unverified marker.
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "adopted", Target: "t",
		EvidenceIDs: []string{evidence.ID}, SourceAssignmentID: source.ID,
	}); err != nil {
		t.Fatal(err)
	}
	good, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w1", Kind: TeamPostServiceHit, Text: "real observation",
		EvidenceIDs: []string{evidence.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	realOnly, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w1", Kind: TeamPostServiceHit, Text: "unadopted observation",
		EvidenceIDs: []string{uncorroborated.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	bad, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w1", Kind: TeamPostFindingClaim, Text: "unbacked claim",
		EvidenceIDs: []string{messageEvent.ID},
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
	if byID[good.ID].Unverified || !byID[good.ID].EvidenceBacked {
		t.Fatalf("finding-adopted message marked unverified: %+v", byID[good.ID])
	}
	// Citing a real evidence row is provenance, not support: the message text
	// was not adopted by a verified finding, so it stays a lead while
	// EvidenceBacked records that the ids are real.
	if !byID[realOnly.ID].Unverified || !byID[realOnly.ID].EvidenceBacked {
		t.Fatalf("unadopted real-evidence message lost its unverified marker: %+v", byID[realOnly.ID])
	}
	if !byID[bad.ID].Unverified || byID[bad.ID].EvidenceBacked {
		t.Fatalf("message citing a non-evidence event stayed verified: %+v", byID[bad.ID])
	}
	room, err := BuildWarRoom(ctx, tl, runID, TeamConfig{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	text := room.Text()
	if !strings.Contains(text, "[unverified] "+bad.Text) {
		t.Fatalf("unverified message not marked in war room:\n%s", text)
	}
	if !strings.Contains(text, "[unverified] "+realOnly.Text) {
		t.Fatalf("unadopted real-evidence message not marked in war room:\n%s", text)
	}
	if strings.Contains(text, "[unverified] "+good.Text) {
		t.Fatalf("verified message was marked in war room:\n%s", text)
	}
}

// team_post drops evidence ids that are not real EventEvidence rows, and an
// inbox preview that references a legacy EventFinding renders [unverified]
// without changing the stored event text.
func TestTeamPostEvidenceAndInboxPreview(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	evidence, err := tl.Append(ctx, Event{RunID: runID, Actor: "w1", Kind: EventEvidence, Target: "t", Summary: "raw observation"})
	if err != nil {
		t.Fatal(err)
	}
	nonEvidence, err := tl.Append(ctx, Event{RunID: runID, Actor: "w1", Kind: EventMessage, Target: "t", Summary: "chat"})
	if err != nil {
		t.Fatal(err)
	}

	session := newTestTeamSession(t, tl, runID, "w1", "a1")
	rejected, _ := json.Marshal(TeamPost{
		Kind: TeamPostCredential, Text: "claim citing chat",
		Evidence: []string{nonEvidence.ID},
	})
	session.handlePost(ctx, rejected)
	accepted, _ := json.Marshal(TeamPost{
		Kind: TeamPostCredential, Text: "claim citing evidence",
		Evidence: []string{evidence.ID},
	})
	session.handlePost(ctx, accepted)

	messages, err := tl.Messages(ctx, runID, MessageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 {
		t.Fatalf("messages = %+v", messages)
	}
	unverified := 0
	for _, message := range messages {
		switch message.Text {
		case "claim citing chat":
			if len(message.EvidenceIDs) != 0 || !message.Unverified || message.EvidenceBacked {
				t.Fatalf("team_post kept non-evidence id: %+v", message)
			}
			unverified++
		case "claim citing evidence":
			// The id is a real evidence row, but no verified finding has
			// adopted it, so the claim stays unverified while EvidenceBacked
			// records the real citation.
			if len(message.EvidenceIDs) != 1 || message.EvidenceIDs[0] != evidence.ID ||
				!message.Unverified || !message.EvidenceBacked {
				t.Fatalf("team_post mishandled real evidence: %+v", message)
			}
			unverified++
		}
	}
	if unverified != 2 {
		t.Fatalf("unexpected messages: %+v", messages)
	}

	// Legacy inbox preview: a message cites a finding event (never raw
	// evidence), so the preview is marked in the display layer.
	legacyFinding, err := tl.AddFinding(ctx, Finding{RunID: runID, Actor: "w1", Kind: FindingLead, Title: "legacy lead", Target: "t"})
	if err != nil {
		t.Fatal(err)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventFinding}})
	if err != nil {
		t.Fatal(err)
	}
	var findingEventID string
	for _, event := range events {
		if event.FindingID == legacyFinding.ID {
			findingEventID = event.ID
		}
	}
	session.pushInbox(ctx, Message{
		ID: "msg-legacy", RunID: runID, Actor: "w2", Kind: TeamPostFindingClaim,
		Visibility: VisibilityBroadcast, Text: "legacy claim",
		EvidenceIDs: []string{findingEventID},
	}, TrustTable{})
	rawInbox, err := os.ReadFile(session.channel.InboxPath)
	if err != nil {
		t.Fatal(err)
	}
	var entry InboxEntry
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(rawInbox))), &entry); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(entry.EvidenceText, findingUnverifiedLabel) {
		t.Fatalf("inbox preview not marked: %q", entry.EvidenceText)
	}
}

// CapturedFlags is a CTF display extractor over real EventEvidence rows, not a
// trust gate. A finding's own title/summary text is never scanned, so
// `flag{FAKE}` on an evidence-linked finding is not extracted. An uncited real
// evidence body still counts, while a non-evidence row and a cross-run row do
// not.
func TestCapturedFlagsExtractsOnlyRealEvidenceBodies(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	plain, source := addOwnedEvidence(t, tl, runID, "w1", "plain observation", "")
	fake, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Target: "t",
		Title: "flag{FAKE_TITLE}", Summary: "flag{FAKE_SUMMARY}", EvidenceIDs: []string{plain.ID},
		SourceAssignmentID: source.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if fake.Unverified {
		t.Fatalf("test setup: evidence-linked finding should verify: %+v", fake)
	}
	// No finding cites this row; raw evidence is still displayed.
	if _, err := tl.Append(ctx, Event{RunID: runID, Actor: "w1", Kind: EventEvidence, Target: "t", Body: "observed flag{UNCITED_REAL}"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Append(ctx, Event{RunID: runID, Actor: "w1", Kind: EventMessage, Target: "t", Body: "flag{NON_EVIDENCE}"}); err != nil {
		t.Fatal(err)
	}
	other, _, err := tl.st.CreateRun(store.Run{Mode: "ctf", Target: "http://other", Objective: "elsewhere"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Append(ctx, Event{RunID: other.ID, Actor: "w2", Kind: EventEvidence, Target: "t", Body: "flag{CROSS_RUN}"}); err != nil {
		t.Fatal(err)
	}
	flags, err := tl.CapturedFlags(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(flags, ",")
	if !strings.Contains(joined, "flag{UNCITED_REAL}") {
		t.Fatalf("uncited real evidence body flag missing: %v", flags)
	}
	for _, unwanted := range []string{"FAKE_TITLE", "FAKE_SUMMARY", "NON_EVIDENCE", "CROSS_RUN"} {
		if strings.Contains(joined, unwanted) {
			t.Fatalf("non-evidence flag %q leaked into %v", unwanted, flags)
		}
	}
}
