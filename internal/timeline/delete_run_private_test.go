package timeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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
	seq, err := tl.MaxMessageSeq(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := tl.MarkPrivateDelivered(ctx, run.ID, message.Recipient, seq); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Append(ctx, Event{RunID: run.ID, Actor: "worker-a", Kind: EventEvidence, Summary: "public", Body: "public body"}); err != nil {
		t.Fatal(err)
	}

	teamDir := filepath.Join(os.TempDir(), "nullbyte-team", safeTeamPathComponent(run.ID))
	if err := os.MkdirAll(teamDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(teamDir, "acks-api-worker-1.jsonl"), []byte("ack"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteRun(run.ID); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if _, err := os.Stat(teamDir); !os.IsNotExist(err) {
		t.Fatalf("persistent team ack directory survived DeleteRun: %v", err)
	}

	tables := []string{
		"timeline_events", "timeline_findings", "timeline_assignments",
		"timeline_goals", "timeline_checkpoints", "timeline_briefs",
		"timeline_messages", "timeline_private_evidence", "timeline_sub_events",
		"timeline_team_trust", "timeline_team_deliveries", "timeline_team_private_delivered",
		"timeline_team_private_claims",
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
	if err := tl.MarkPrivateDelivered(ctx, run2.ID, "worker-b", 1); err != nil {
		t.Fatal(err)
	}
	teamDir2 := filepath.Join(os.TempDir(), "nullbyte-team", safeTeamPathComponent(run2.ID))
	if err := os.MkdirAll(teamDir2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(teamDir2, "acks-api-worker-1.jsonl"), []byte("ack"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteProject(project.ID); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if _, err := os.Stat(teamDir2); !os.IsNotExist(err) {
		t.Fatalf("persistent team ack directory survived DeleteProject: %v", err)
	}
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM timeline_private_evidence WHERE run_id=?`, run2.ID).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("private raw survived DeleteProject: %d row(s)", leaked)
	}
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM timeline_team_private_delivered WHERE run_id=?`, run2.ID).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("private delivery ledger survived DeleteProject: %d row(s)", leaked)
	}
}

func TestDeleteRunCleansTeamDirsForSpecialRunIDs(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	longID := strings.Repeat("x", 90)
	for _, id := range []string{".hidden", "a.", "...", longID} {
		run, _, err := st.CreateRun(store.Run{ID: id, Mode: "ctf", Target: "t", Objective: "o"})
		if err != nil {
			t.Fatalf("create run %q: %v", id, err)
		}
		component := safeTeamPathComponent(run.ID)
		dir := filepath.Join(os.TempDir(), "nullbyte-team", component)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "acks-api-worker-1.jsonl"), []byte("ack"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := st.DeleteRun(run.ID); err != nil {
			t.Fatalf("delete run %q: %v", id, err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("team dir for run %q (%q) survived DeleteRun: %v", id, component, err)
		}
	}
}
