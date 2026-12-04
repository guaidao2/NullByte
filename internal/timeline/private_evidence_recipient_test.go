package timeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/tool"
)

func newPrivateEvidenceFixture(t *testing.T) (*Store, string, Event, PrivateEvidence) {
	t.Helper()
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
	public, err := tl.Append(context.Background(), Event{
		RunID: run.ID, Actor: "worker-a", Kind: EventEvidence,
		Summary: "public evidence", Body: "PUBLIC-BODY",
	})
	if err != nil {
		t.Fatal(err)
	}
	private, err := tl.AppendPrivateEvidence(context.Background(), PrivateEvidence{
		RunID: run.ID, Actor: "worker-a", AssignmentID: "asg-a",
		Recipient: "worker-b", Summary: "private raw", Body: "PRIVATE-RAW-BODY",
	})
	if err != nil {
		t.Fatal(err)
	}
	return tl, run.ID, public, private
}

// A private message may cite a public event AND a private raw (handlePost
// appends the private id last). The recipient inbox must carry every cited id
// and the private raw preview, not the first public event.
func TestPrivateMessageInboxCarriesAllEvidenceRefs(t *testing.T) {
	tl, runID, public, private := newPrivateEvidenceFixture(t)
	ctx := context.Background()
	message, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "worker-a", AssignmentID: "asg-a",
		Kind: TeamPostCredential, Visibility: VisibilityPrivate, Recipient: "worker-b",
		Text: "use this", EvidenceIDs: []string{public.ID, private.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	inboxPath := filepath.Join(t.TempDir(), "team-inbox.jsonl")
	session := &teamSession{
		store: tl,
		channel: &TeamChannel{
			RunID: runID, WorkerID: "worker-b", AssignmentID: "asg-b", InboxPath: inboxPath,
		},
		deliveredDomains: map[string]map[string]bool{},
	}
	session.pushInbox(ctx, message, TrustTable{})
	raw, err := os.ReadFile(inboxPath)
	if err != nil {
		t.Fatal(err)
	}
	var entry InboxEntry
	line := strings.TrimSpace(string(raw))
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		t.Fatalf("inbox entry: %v (%q)", err, line)
	}
	if len(entry.Evidence) != 2 || entry.Evidence[0] != public.ID || entry.Evidence[1] != private.ID {
		t.Fatalf("evidence refs = %+v, want both cited ids in order", entry.Evidence)
	}
	if entry.EvidenceText != "PRIVATE-RAW-BODY" {
		t.Fatalf("evidence preview = %q, want the private raw (not the public first ref)", entry.EvidenceText)
	}
}

// The recipient-only tool resolves private ids for its own worker id or
// assignment id and returns nothing for anyone else.
func TestPrivateEvidenceToolIsRecipientScoped(t *testing.T) {
	tl, runID, _, private := newPrivateEvidenceFixture(t)
	ctx := context.Background()
	call := llm.ToolCall{Name: "read_private_evidence", Arguments: json.RawMessage(`{"ids":["` + private.ID + `"]}`)}

	recipient := &workerExecutor{privateRead: func(callCtx context.Context, ids []string) ([]PrivateEvidence, error) {
		return tl.PrivateEvidenceForWorker(callCtx, runID, "worker-b", "asg-b", ids)
	}}
	out, err := recipient.Execute(ctx, call)
	if err != nil {
		t.Fatalf("recipient read failed: %v", err)
	}
	if !strings.Contains(out, "PRIVATE-RAW-BODY") {
		t.Fatalf("recipient did not receive the private raw: %s", out)
	}

	other := &workerExecutor{privateRead: func(callCtx context.Context, ids []string) ([]PrivateEvidence, error) {
		return tl.PrivateEvidenceForWorker(callCtx, runID, "worker-c", "asg-c", ids)
	}}
	out, err = other.Execute(ctx, call)
	if err != nil {
		t.Fatalf("non-recipient read must not error: %v", err)
	}
	if strings.Contains(out, "PRIVATE-RAW-BODY") {
		t.Fatalf("non-recipient read private raw: %s", out)
	}

	assignmentPrivate, err := tl.AppendPrivateEvidence(ctx, PrivateEvidence{
		RunID: runID, Actor: "worker-a", AssignmentID: "asg-a",
		Recipient: "asg-b", Summary: "assignment-addressed raw", Body: "PRIVATE-ASSIGNMENT-BODY",
	})
	if err != nil {
		t.Fatal(err)
	}
	assignmentCall := llm.ToolCall{Name: "read_private_evidence", Arguments: json.RawMessage(`{"ids":["` + assignmentPrivate.ID + `"]}`)}
	assignmentRecipient := &workerExecutor{privateRead: func(callCtx context.Context, ids []string) ([]PrivateEvidence, error) {
		return tl.PrivateEvidenceForWorker(callCtx, runID, "", "asg-b", ids)
	}}
	out, err = assignmentRecipient.Execute(ctx, assignmentCall)
	if err != nil || !strings.Contains(out, "PRIVATE-ASSIGNMENT-BODY") {
		t.Fatalf("assignment-id recipient could not read private raw: %v %s", err, out)
	}
}

// The planner gets only the timeline tool; read_private_evidence is offered to
// a team worker and never to the planner.
func TestPrivateEvidenceToolIsNotOfferedToPlanner(t *testing.T) {
	tl, runID, _, _ := newPrivateEvidenceFixture(t)
	planner := NewTimelineTool(tl, runID, Goal{})
	for _, spec := range planner.Specs() {
		if spec.Name == "read_private_evidence" {
			t.Fatal("planner was offered read_private_evidence")
		}
	}
	registry := tool.Build(tool.Env{Workspace: t.TempDir()})
	worker := &workerExecutor{
		base: registry,
		privateRead: func(ctx context.Context, ids []string) ([]PrivateEvidence, error) {
			return nil, nil
		},
	}
	offered := false
	for _, spec := range worker.Specs() {
		if spec.Name == "read_private_evidence" {
			offered = true
		}
	}
	if !offered {
		t.Fatal("team worker was not offered read_private_evidence")
	}
	plainWorker := &workerExecutor{base: registry}
	for _, spec := range plainWorker.Specs() {
		if spec.Name == "read_private_evidence" {
			t.Fatal("worker without a team channel was offered read_private_evidence")
		}
	}
}
