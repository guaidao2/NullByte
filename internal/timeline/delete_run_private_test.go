package timeline

import (
	"context"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
)

// Deleting a run must remove every run-scoped timeline table, including the
// team-ops tables that have no foreign key back to runs. A private raw
// observation is the dangerous one: it can hold credentials or internal
// addresses and used to survive DeleteRun.
func TestDeleteRunRemovesPrivateEvidenceAndTeamTables(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	tl, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const secret = "PRIVATE-ONLY-RAW admin:SuperSecret123"
	if _, err := tl.AppendPrivateEvidence(ctx, PrivateEvidence{
		RunID: run.ID, Actor: "worker-a", AssignmentID: "asg-1",
		Recipient: "worker-b", Summary: "private raw", Body: secret,
	}); err != nil {
		t.Fatal(err)
	}
	message, err := tl.PostMessage(ctx, Message{
		RunID: run.ID, Actor: "worker-a", AssignmentID: "asg-1",
		Kind: TeamPostCredential, Visibility: VisibilityPrivate, Recipient: "worker-b",
		Text: "look at this",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AppendSubEvent(ctx, SubEvent{
		RunID: run.ID, AssignmentID: "asg-1", Tool: "shell", ArgsSummary: "id", ResultSummary: "uid=0",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tl.BumpTrust(ctx, run.ID, "worker-a", "recon", 0.1); err != nil {
		t.Fatal(err)
	}
	if err := tl.RecordDelivery(ctx, run.ID, "asg-1", message.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Append(ctx, Event{RunID: run.ID, Actor: "worker-a", Kind: EventEvidence, Summary: "public", Body: "public body"}); err != nil {
		t.Fatal(err)
	}

	if err := st.DeleteRun(run.ID); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}

	tables := []string{
		"timeline_events", "timeline_findings", "timeline_assignments",
		"timeline_goals", "timeline_checkpoints", "timeline_briefs",
		"timeline_messages", "timeline_private_evidence", "timeline_sub_events",
		"timeline_team_trust", "timeline_team_deliveries",
	}
	for _, table := range tables {
		var count int
		if err := st.DB.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE run_id=?`, run.ID).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s still has %d row(s) for the deleted run", table, count)
		}
	}
	var leaked int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM timeline_private_evidence WHERE body=?`, secret).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("private raw credential survived DeleteRun: %d row(s)", leaked)
	}
	// DeleteProject uses the same table list; a run under a deleted project
	// must not leak either.
	project, err := st.CreateProject(store.Project{Name: "disposable"})
	if err != nil {
		t.Fatal(err)
	}
	run2, _, err := st.CreateRun(store.Run{ProjectID: project.ID, Mode: "ctf", Target: "http://chal2", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AppendPrivateEvidence(ctx, PrivateEvidence{
		RunID: run2.ID, Actor: "worker-a", Recipient: "worker-b", Body: "project-private-raw",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteProject(project.ID); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM timeline_private_evidence WHERE run_id=?`, run2.ID).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("private raw survived DeleteProject: %d row(s)", leaked)
	}
}
