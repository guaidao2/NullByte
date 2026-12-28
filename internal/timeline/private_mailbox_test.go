package timeline

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
)

func newMailboxSession(t *testing.T, tl *Store, runID, workerID, assignmentID string) *teamSession {
	t.Helper()
	dir := t.TempDir()
	inboxPath := filepath.Join(dir, "inbox.jsonl")
	ackPath := filepath.Join(dir, "ack.jsonl")
	if err := os.WriteFile(inboxPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ackPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cursor, err := tl.MaxMessageSeq(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	close(done)
	return &teamSession{
		store: tl,
		cfg:   TeamConfig{Enabled: true}.normalized(),
		channel: &TeamChannel{
			RunID: runID, WorkerID: workerID, AssignmentID: assignmentID, InboxPath: inboxPath, AckPath: ackPath,
		},
		ctx: ctx, cancel: cancel, done: done, dir: dir,
		cursor:           cursor,
		deliveredDomains: map[string]map[string]bool{},
		inboxedPrivate:   map[string]bool{},
		heldPrivateLocks: map[string]*sync.Mutex{},
	}
}

func postPrivate(t *testing.T, tl *Store, runID, recipient, text string) Message {
	t.Helper()
	message, err := tl.PostMessage(context.Background(), Message{
		RunID: runID, Actor: "peer-worker", Kind: TeamPostAsk,
		Visibility: VisibilityPrivate, Recipient: recipient, Text: text,
	})
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func inboxText(entries []InboxEntry, text string) int {
	count := 0
	for _, entry := range entries {
		if entry.Text == text {
			count++
		}
	}
	return count
}

func TestPrivateMailboxOfflineRecipientGetsOnce(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	postPrivate(t, tl, runID, "api-worker-1", "offline secret")
	// New session starts after the message was appended: the broadcast cursor is
	// already past it, but the private mailbox must still deliver it.
	session := newMailboxSession(t, tl, runID, "api-worker-1", "asg-new")
	session.deliver(ctx)
	entries := readInboxEntries(t, session)
	if inboxText(entries, "offline secret") != 1 {
		t.Fatalf("offline private delivered = %d, want 1 (%+v)", inboxText(entries, "offline secret"), entries)
	}
	// A second deliver before the worker drains must not duplicate the inbox line.
	session.deliver(ctx)
	if inboxText(readInboxEntries(t, session), "offline secret") != 1 {
		t.Fatal("private mail was delivered twice in one session")
	}
	// Drain renders the entry and writes an ack; the parent then records it.
	(&teamClient{channel: session.channel}).drainInbox()
	session.deliver(ctx)
	// A later session for the same stable worker slot must not receive it again.
	next := newMailboxSession(t, tl, runID, "api-worker-1", "asg-later")
	next.deliver(ctx)
	if inboxText(readInboxEntries(t, next), "offline secret") != 0 {
		t.Fatal("already delivered private mail was replayed to a later session")
	}
}

func TestPrivateMailboxOnlineThenNextSessionNoReplay(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	session := newMailboxSession(t, tl, runID, "api-worker-1", "asg-1")
	postPrivate(t, tl, runID, "api-worker-1", "online message")
	session.deliver(ctx)
	if inboxText(readInboxEntries(t, session), "online message") != 1 {
		t.Fatal("online private message was not delivered")
	}
	(&teamClient{channel: session.channel}).drainInbox()
	session.deliver(ctx)
	next := newMailboxSession(t, tl, runID, "api-worker-1", "asg-2")
	next.deliver(ctx)
	if inboxText(readInboxEntries(t, next), "online message") != 0 {
		t.Fatal("online private message was replayed after session ended")
	}
}

func TestPrivateMailboxAssignmentRecipient(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	postPrivate(t, tl, runID, "asg-target", "to assignment")
	recipient := newMailboxSession(t, tl, runID, "api-worker-9", "asg-target")
	recipient.deliver(ctx)
	if inboxText(readInboxEntries(t, recipient), "to assignment") != 1 {
		t.Fatal("assignment-addressed private message was not delivered")
	}
	(&teamClient{channel: recipient.channel}).drainInbox()
	recipient.deliver(ctx)
	other := newMailboxSession(t, tl, runID, "api-worker-9", "asg-other")
	other.deliver(ctx)
	if inboxText(readInboxEntries(t, other), "to assignment") != 0 {
		t.Fatal("assignment-addressed private message leaked to another assignment")
	}
	// A replacement worker for the same assignment must not get it again.
	replacement := newMailboxSession(t, tl, runID, "api-worker-10", "asg-target")
	replacement.deliver(ctx)
	if inboxText(readInboxEntries(t, replacement), "to assignment") != 0 {
		t.Fatal("assignment-addressed private message was replayed to a replacement session")
	}
}

func TestPrivateMailboxBatchesOverWindowLimit(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	for i := 0; i < teamDeliveryMaxPerInboxWindow+5; i++ {
		postPrivate(t, tl, runID, "api-worker-1", "batch-"+itoaPrivate(i))
	}
	session := newMailboxSession(t, tl, runID, "api-worker-1", "asg-batch")
	for i := 0; i < 5; i++ {
		session.deliver(ctx)
	}
	first := readInboxEntries(t, session)
	if len(first) != teamDeliveryMaxPerInboxWindow {
		t.Fatalf("first window after repeated deliver = %d, want %d", len(first), teamDeliveryMaxPerInboxWindow)
	}
	client := &teamClient{channel: session.channel}
	countMessages := func(messages []llm.Message) int {
		total := 0
		for i := 0; i < teamDeliveryMaxPerInboxWindow+5; i++ {
			marker := " " + "batch-" + itoaPrivate(i) + "\n"
			for _, msg := range messages {
				if strings.Contains(msg.Content, marker) {
					total++
				}
			}
		}
		return total
	}
	firstDrain := client.drainInbox()
	if got := countMessages(firstDrain); got != teamDeliveryMaxPerInboxWindow {
		t.Fatalf("first drain rendered %d private messages, want %d", got, teamDeliveryMaxPerInboxWindow)
	}
	// Flush acks, then deliver the remaining five into the same inbox file.
	session.deliver(ctx)
	second := readInboxEntries(t, session)
	if len(second) != teamDeliveryMaxPerInboxWindow+5 {
		t.Fatalf("after second window = %d, want %d", len(second), teamDeliveryMaxPerInboxWindow+5)
	}
	secondDrain := client.drainInbox()
	if got := countMessages(secondDrain); got != 5 {
		t.Fatalf("second drain rendered %d private messages, want 5", got)
	}
	var all strings.Builder
	for _, msg := range append(firstDrain, secondDrain...) {
		all.WriteString(msg.Content)
	}
	for i := 0; i < teamDeliveryMaxPerInboxWindow+5; i++ {
		if !strings.Contains(all.String(), "batch-"+itoaPrivate(i)) {
			t.Fatalf("drained inbox missing batch-%d", i)
		}
	}
}

func teamToolCall(name string) llm.ToolCall {
	return llm.ToolCall{ID: "call-" + name, Name: name, Arguments: json.RawMessage(`{}`)}
}

func itoaPrivate(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

func TestTeamListReturnsActiveAssignmentsOnly(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	a, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "active objective"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tl.ClaimAssignment(ctx, runID, "api-worker-2"); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "pending objective"}); err != nil {
		t.Fatal(err)
	}
	client := &teamClient{channel: &TeamChannel{}, listRoster: func(ctx context.Context) (string, error) {
		return teamRosterText(ctx, tl, runID)
	}}
	executor := &teamExecutor{client: client}
	out, err := executor.Execute(ctx, teamToolCall("team_list"))
	if err != nil {
		t.Fatal(err)
	}
	var roster struct {
		Active []struct {
			AssignmentID string `json:"assignmentId"`
			Worker       string `json:"worker"`
			Objective    string `json:"objective"`
		} `json:"active"`
	}
	if err := json.Unmarshal([]byte(out), &roster); err != nil {
		t.Fatal(err)
	}
	if len(roster.Active) != 1 || roster.Active[0].AssignmentID != a.ID ||
		roster.Active[0].Worker != "api-worker-2" || !strings.Contains(roster.Active[0].Objective, "active objective") {
		t.Fatalf("roster = %+v", roster)
	}
	if strings.Contains(out, "pending objective") {
		t.Fatalf("team_list exposed a pending assignment: %s", out)
	}
}

func TestPrivateMailboxUnackedSessionEndRedeliversToNextSession(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	postPrivate(t, tl, runID, "api-worker-1", "unacked private")
	first := newMailboxSession(t, tl, runID, "api-worker-1", "asg-first")
	first.deliver(ctx)
	if inboxText(readInboxEntries(t, first), "unacked private") != 1 {
		t.Fatal("first session did not receive private mail")
	}
	// End the session without draining/acking: the message must survive.
	first.Close(false)
	second := newMailboxSession(t, tl, runID, "api-worker-1", "asg-second")
	second.deliver(ctx)
	if inboxText(readInboxEntries(t, second), "unacked private") != 1 {
		t.Fatal("unacked private mail was not redelivered to the next session")
	}
	(&teamClient{channel: second.channel}).drainInbox()
	second.deliver(ctx)
	second.Close(false)
	third := newMailboxSession(t, tl, runID, "api-worker-1", "asg-third")
	third.deliver(ctx)
	if inboxText(readInboxEntries(t, third), "unacked private") != 0 {
		t.Fatal("acked private mail was replayed")
	}
	third.Close(false)
}

func TestPrivateMailboxConcurrentSessionsDeliverOnce(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	postPrivate(t, tl, runID, "api-worker-1", "concurrent private")
	a := newMailboxSession(t, tl, runID, "api-worker-1", "asg-a")
	b := newMailboxSession(t, tl, runID, "api-worker-1", "asg-b")
	a.deliver(ctx)
	b.deliver(ctx)
	total := inboxText(readInboxEntries(t, a), "concurrent private") + inboxText(readInboxEntries(t, b), "concurrent private")
	if total != 1 {
		t.Fatalf("concurrent sessions delivered private mail %d times, want 1", total)
	}
	// Closing the session that owns delivery without an ack releases the lock;
	// the next session can pick it up.
	a.Close(false)
	b.Close(false)
	c := newMailboxSession(t, tl, runID, "api-worker-1", "asg-c")
	c.deliver(ctx)
	if inboxText(readInboxEntries(t, c), "concurrent private") != 1 {
		t.Fatal("mail was lost after the owning session closed without ack")
	}
	c.Close(false)
}

func TestPrivateMailboxAckMarkFailureRetriesWithoutDuplicateInbox(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	postPrivate(t, tl, runID, "api-worker-1", "mark failure private")
	session := newMailboxSession(t, tl, runID, "api-worker-1", "asg-mark")
	session.deliver(ctx)
	(&teamClient{channel: session.channel}).drainInbox()
	if _, err := tl.st.DB.ExecContext(ctx, `ALTER TABLE timeline_team_private_delivered RENAME TO timeline_team_private_delivered_tmp`); err != nil {
		t.Fatal(err)
	}
	// Mark fails; the ack must be retained and no duplicate inbox line may appear.
	session.deliver(ctx)
	entries := readInboxEntries(t, session)
	if inboxText(entries, "mark failure private") != 1 {
		t.Fatalf("mark failure duplicated or lost the inbox entry: %+v", entries)
	}
	var noted bool
	for _, entry := range entries {
		if entry.Kind == "system" && strings.Contains(entry.Text, "private ack deferred") {
			noted = true
		}
	}
	if !noted {
		t.Fatal("mark failure was swallowed without a visible note")
	}
	if _, err := tl.st.DB.ExecContext(ctx, `ALTER TABLE timeline_team_private_delivered_tmp RENAME TO timeline_team_private_delivered`); err != nil {
		t.Fatal(err)
	}
	session.deliver(ctx)
	if inboxText(readInboxEntries(t, session), "mark failure private") != 1 {
		t.Fatal("retry duplicated the inbox entry")
	}
	session.Close(false)
	next := newMailboxSession(t, tl, runID, "api-worker-1", "asg-after")
	next.deliver(ctx)
	if inboxText(readInboxEntries(t, next), "mark failure private") != 0 {
		t.Fatal("private mail was redelivered after the ack retry succeeded")
	}
	next.Close(false)
}

func TestPrivateMailboxBackfillsLegacyDeliveries(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	message := postPrivate(t, tl, runID, "api-worker-1", "legacy delivered private")
	if err := tl.RecordDelivery(ctx, runID, "asg-online", message.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.st.DB.ExecContext(ctx, `DELETE FROM timeline_team_private_delivered WHERE run_id=?`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.st.DB.ExecContext(ctx, `DELETE FROM timeline_meta WHERE key='migration:team_private_backfill_v1'`); err != nil {
		t.Fatal(err)
	}
	// Reopening the timeline reruns the one-time backfill marker.
	if _, err := New(tl.st); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := tl.st.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM timeline_team_private_delivered WHERE run_id=?`, runID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("backfilled ledger rows = %d, want 1", count)
	}
	session := newMailboxSession(t, tl, runID, "api-worker-1", "asg-online")
	session.deliver(ctx)
	if inboxText(readInboxEntries(t, session), "legacy delivered private") != 0 {
		t.Fatal("legacy already-delivered private mail was replayed")
	}
	session.Close(false)
}

func TestPrivateMailboxClaimRecoversAfterStaleOwner(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	postPrivate(t, tl, runID, "api-worker-1", "stale claim private")
	a := newMailboxSession(t, tl, runID, "api-worker-1", "asg-a")
	a.deliver(ctx)
	if inboxText(readInboxEntries(t, a), "stale claim private") != 1 {
		t.Fatal("first session did not receive private mail")
	}
	// Simulate a crashed owner: release only the in-process lock, leave the DB
	// claim behind, then age it beyond the TTL.
	a.releasePrivateLocks()
	if _, err := tl.st.DB.ExecContext(ctx, `UPDATE timeline_team_private_claims SET claimed_at=? WHERE run_id=?`,
		time.Now().Add(-3*privateMailClaimTTL).UTC().Format(time.RFC3339Nano), runID); err != nil {
		t.Fatal(err)
	}
	b := newMailboxSession(t, tl, runID, "api-worker-1", "asg-b")
	b.deliver(ctx)
	if inboxText(readInboxEntries(t, b), "stale claim private") != 1 {
		t.Fatal("stale delivery claim was not recovered")
	}
	b.Close(false)
}

func TestPrivateMailboxIgnoresForgedAck(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	postPrivate(t, tl, runID, "api-worker-1", "worker1 mail")
	other := postPrivate(t, tl, runID, "api-worker-2", "worker2 mail")
	a := newMailboxSession(t, tl, runID, "api-worker-1", "asg-a")
	a.deliver(ctx)
	// Forge an ack from worker-1 for worker-2's message.
	forged, _ := json.Marshal(privateAck{ID: other.ID, Seq: other.Seq, Recipient: "api-worker-2"})
	if err := appendJSONLine(a.channel.AckPath, forged); err != nil {
		t.Fatal(err)
	}
	if err := appendJSONLine(a.channel.AckPath, []byte("not-json")); err != nil {
		t.Fatal(err)
	}
	a.deliver(ctx)
	entries := readInboxEntries(t, a)
	var noted, malformed bool
	for _, entry := range entries {
		if entry.Kind == "system" && strings.Contains(entry.Text, "foreign private ack ignored") {
			noted = true
		}
		if entry.Kind == "system" && strings.Contains(entry.Text, "malformed private ack ignored") {
			malformed = true
		}
	}
	if !noted || !malformed {
		t.Fatalf("foreign ack noted=%v malformed noted=%v", noted, malformed)
	}
	b := newMailboxSession(t, tl, runID, "api-worker-2", "asg-b")
	b.deliver(ctx)
	if inboxText(readInboxEntries(t, b), "worker2 mail") != 1 {
		t.Fatal("forged ack prematurely marked another recipient's message")
	}
	a.Close(false)
	b.Close(false)
}

func TestPrivateMailboxUnackedSurvivesReopen(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	postPrivate(t, tl, runID, "api-worker-1", "reopen private")
	a := newMailboxSession(t, tl, runID, "api-worker-1", "asg-a")
	a.deliver(ctx)
	if inboxText(readInboxEntries(t, a), "reopen private") != 1 {
		t.Fatal("first session did not receive private mail")
	}
	a.Close(false) // session ends without drain/ack
	// Reopening the store must not treat the unacked inbox write as delivered.
	if _, err := New(tl.st); err != nil {
		t.Fatal(err)
	}
	b := newMailboxSession(t, tl, runID, "api-worker-1", "asg-b")
	b.deliver(ctx)
	if inboxText(readInboxEntries(t, b), "reopen private") != 1 {
		t.Fatal("unacked private mail was lost after store reopen")
	}
	b.Close(false)
}

func TestPrivateMailboxCloseAckFailureRetriesWithoutReplay(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	postPrivate(t, tl, runID, "api-worker-1", "close failure private")
	a := newMailboxSession(t, tl, runID, "api-worker-1", "asg-a")
	a.deliver(ctx)
	(&teamClient{channel: a.channel}).drainInbox()
	if _, err := tl.st.DB.ExecContext(ctx, `ALTER TABLE timeline_team_private_delivered RENAME TO timeline_team_private_delivered_tmp`); err != nil {
		t.Fatal(err)
	}
	a.Close(false) // flushAcks fails; ack file/claims must survive
	if _, err := tl.st.DB.ExecContext(ctx, `ALTER TABLE timeline_team_private_delivered_tmp RENAME TO timeline_team_private_delivered`); err != nil {
		t.Fatal(err)
	}
	b := newMailboxSession(t, tl, runID, "api-worker-1", "asg-b")
	b.channel.AckPath = a.channel.AckPath
	b.deliver(ctx)
	if inboxText(readInboxEntries(t, b), "close failure private") != 0 {
		t.Fatal("private mail was replayed after ack retry on the next session")
	}
	b.Close(false)
}

func TestPrivateMailboxRenewAndLateOwnerAck(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	message := postPrivate(t, tl, runID, "api-worker-1", "claim owner private")
	if !(message.Seq > 0) {
		var seq int64
		if err := tl.st.DB.QueryRowContext(ctx, `SELECT seq FROM timeline_messages WHERE id=?`, message.ID).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		message.Seq = seq
	}
	ok, err := tl.ClaimPrivateMessage(ctx, runID, message.Recipient, message.Seq, "owner-old", privateMailClaimTTL)
	if err != nil || !ok {
		t.Fatalf("first claim = %v, %v", ok, err)
	}
	// Age the claim, renew it for the long-running owner, then a new owner
	// must still be rejected.
	old := time.Now().Add(-3 * privateMailClaimTTL).UTC().Format(time.RFC3339Nano)
	if _, err := tl.st.DB.ExecContext(ctx, `UPDATE timeline_team_private_claims SET claimed_at=? WHERE run_id=?`, old, runID); err != nil {
		t.Fatal(err)
	}
	if err := tl.RenewPrivateClaims(ctx, runID, "owner-old"); err != nil {
		t.Fatal(err)
	}
	if ok, err := tl.ClaimPrivateMessage(ctx, runID, message.Recipient, message.Seq, "owner-new", privateMailClaimTTL); err != nil || ok {
		t.Fatalf("renewed claim was stolen: ok=%v err=%v", ok, err)
	}
	// Let the old claim expire and let the new owner steal it.
	if _, err := tl.st.DB.ExecContext(ctx, `UPDATE timeline_team_private_claims SET claimed_at=? WHERE run_id=?`, old, runID); err != nil {
		t.Fatal(err)
	}
	if ok, err := tl.ClaimPrivateMessage(ctx, runID, message.Recipient, message.Seq, "owner-new", privateMailClaimTTL); err != nil || !ok {
		t.Fatalf("stale claim was not reclaimable: ok=%v err=%v", ok, err)
	}
	// A late ack from the old owner must not mark or delete the new claim.
	if err := tl.MarkPrivateDeliveredByOwner(ctx, runID, message.Recipient, message.Seq, "owner-old"); !errors.Is(err, ErrConflict) {
		t.Fatalf("late owner ack err = %v, want ErrConflict", err)
	}
	var owner string
	if err := tl.st.DB.QueryRowContext(ctx, `SELECT owner FROM timeline_team_private_claims WHERE run_id=? AND recipient=? AND message_seq=?`,
		runID, message.Recipient, message.Seq).Scan(&owner); err != nil || owner != "owner-new" {
		t.Fatalf("claim owner = %q, %v; want owner-new", owner, err)
	}
	if err := tl.MarkPrivateDeliveredByOwner(ctx, runID, message.Recipient, message.Seq, "owner-new"); err != nil {
		t.Fatal(err)
	}
}
