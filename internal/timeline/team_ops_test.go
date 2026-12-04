package timeline

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPrivateMessageNotVisibleInWarRoom(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w1", Kind: TeamPostAsk,
		Visibility: VisibilityBroadcast, Text: "who has the credential?",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w2", Kind: TeamPostCredential, Visibility: VisibilityPrivate,
		Recipient: "w1", Text: "private needle secret",
	}); err != nil {
		t.Fatal(err)
	}
	room, err := BuildWarRoom(ctx, tl, runID, TeamConfig{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(room.Broadcasts) != 1 || room.Broadcasts[0].Text != "who has the credential?" {
		t.Fatalf("war room broadcasts = %+v", room.Broadcasts)
	}
	if strings.Contains(room.Text(), "private needle secret") {
		t.Fatal("a private message leaked into the planner war room")
	}
	if strings.Contains(room.WorkerText(), "private needle secret") {
		t.Fatal("a private message leaked into the worker view")
	}
	messages, err := tl.Messages(ctx, runID, MessageFilter{})
	if err != nil || len(messages) != 2 {
		t.Fatalf("private message must be retained: %+v, %v", messages, err)
	}
}

func TestBroadcastBudgetPacesButKeepsMessages(t *testing.T) {
	pending := []Message{
		{Seq: 1, Actor: "a", Kind: TeamPostAsk, Text: "ask", Domain: MessageDomain(TeamPostAsk)},
		{Seq: 2, Actor: "a", Kind: TeamPostCredential, Text: "cred", Domain: MessageDomain(TeamPostCredential)},
		{Seq: 3, Actor: "b", Kind: TeamPostExploitFound, Text: "vector", Domain: MessageDomain(TeamPostExploitFound),
			IntelKind: IntelAttackVector, ExploitableOnPeer: true},
		{Seq: 4, Actor: "a", Kind: TeamPostDeadEnd, Text: "dead", Domain: MessageDomain(TeamPostDeadEnd)},
	}
	selected, rest := SelectBroadcasts(pending, 2, TrustTable{})
	if len(selected) != 2 || len(rest) != 2 {
		t.Fatalf("selected=%d rest=%d, want 2/2", len(selected), len(rest))
	}
	if selected[0].Text != "vector" {
		t.Fatalf("exploitable attack intel must win the first slot: %+v", selected)
	}
	if len(selected)+len(rest) != len(pending) {
		t.Fatal("budgeting must pace messages, never drop them")
	}
}

func TestTrustOnlyOrdersNotFilters(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if err := tl.BumpTrust(ctx, runID, "noisy", MessageDomain(TeamPostCredential), -0.3); err != nil {
		t.Fatal(err)
	}
	if err := tl.BumpTrust(ctx, runID, "reliable", MessageDomain(TeamPostCredential), 0.3); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []string{"noisy", "reliable"} {
		if _, err := tl.PostMessage(ctx, Message{
			RunID: runID, Actor: actor, Kind: TeamPostCredential,
			Visibility: VisibilityBroadcast, Text: actor + " credential",
		}); err != nil {
			t.Fatal(err)
		}
	}
	room, err := BuildWarRoom(ctx, tl, runID, TeamConfig{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(room.Broadcasts) != 2 {
		t.Fatalf("trust must not filter messages out: %+v", room.Broadcasts)
	}
	if room.Broadcasts[0].Actor != "reliable" {
		t.Fatalf("higher-trust source should be shown first: %+v", room.Broadcasts)
	}
	// Trust never touches adjudication: an ordinary finding still lands.
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "noisy", Kind: FindingResult, Title: "still admitted",
		Summary: "finding from a low-trust source", Target: "t",
	}); err != nil {
		t.Fatal(err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("low-trust observation must still be admitted: %+v, %v", findings, err)
	}
}

func TestFindingClaimDoesNotBecomeFinding(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	evidence, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "w1", Kind: EventEvidence, Summary: "raw", Body: "raw output",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "w1", Kind: TeamPostFindingClaim,
		Visibility: VisibilityBroadcast, Text: "I think this is a shell", EvidenceIDs: []string{evidence.ID},
	}); err != nil {
		t.Fatal(err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("a chat claim became a finding: %+v", findings)
	}
	messages, err := tl.Messages(ctx, runID, MessageFilter{})
	if err != nil || len(messages) != 1 {
		t.Fatalf("the claim message itself must be retained: %+v, %v", messages, err)
	}
}

func TestRawEvidenceSurvivesRefutedInterpretation(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	raw := "10.0.0.9 - - [x] POST /upload HTTP/1.1 payload=<?php eval($_POST[x]);?>"
	evidence, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "defender", Kind: EventEvidence, Summary: "incoming payload", Body: raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "defender", Kind: TeamPostExploitFound,
		Visibility: VisibilityBroadcast, Text: "peer payload against /upload",
		EvidenceIDs: []string{evidence.ID}, IntelKind: IntelAttackVector, ExploitableOnPeer: true,
	}); err != nil {
		t.Fatal(err)
	}
	// The interpretation is later refuted. The raw observation and the message
	// must both remain on the append-only ledger.
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "planner", Kind: FindingCorrection, Title: "payload interpretation rejected",
		Summary: "the log line was a benign scanner", Detail: "rechecked logs", Target: "t",
		Status: StatusRejected, EvidenceIDs: []string{evidence.ID},
	}); err != nil {
		t.Fatal(err)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventEvidence}})
	if err != nil || len(events) != 1 || !strings.Contains(events[0].Body, "eval") {
		t.Fatalf("raw evidence was lost after the interpretation was refuted: %+v, %v", events, err)
	}
	messages, err := tl.Messages(ctx, runID, MessageFilter{})
	if err != nil || len(messages) != 1 || !messages[0].ExploitableOnPeer {
		t.Fatalf("intel message was lost: %+v, %v", messages, err)
	}
}

func TestAWDObjectiveKindsCoexistAndShareBroadcast(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	attack, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "10.0.0.1", Objective: "hit peer service", ObjectiveKind: ObjectiveKindAttack,
	})
	if err != nil {
		t.Fatal(err)
	}
	defend, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "10.0.0.2", Objective: "harden upload endpoint", ObjectiveKind: ObjectiveKindDefend,
	})
	if err != nil {
		t.Fatal(err)
	}
	if attack.ObjectiveKind != ObjectiveKindAttack || defend.ObjectiveKind != ObjectiveKindDefend {
		t.Fatalf("objective kinds = %q / %q", attack.ObjectiveKind, defend.ObjectiveKind)
	}
	if _, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "defender", Kind: TeamPostExploitFound,
		Visibility: VisibilityBroadcast, Text: "payload X hits /upload on the shared image",
		IntelKind: IntelAttackVector, ExploitableOnPeer: true,
	}); err != nil {
		t.Fatal(err)
	}
	room, err := BuildWarRoom(ctx, tl, runID, TeamConfig{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	text := room.Text()
	if !strings.Contains(text, "Attack:") || !strings.Contains(text, "Defend:") {
		t.Fatalf("war room must group assignments by objective kind:\n%s", text)
	}
	if !strings.Contains(text, "Reusable attack intel") || !strings.Contains(text, "Vulnerability intel to self-check") {
		t.Fatalf("war room must show the two intel columns:\n%s", text)
	}
	if len(room.AttackIntel) != 1 || len(room.DefenseIntel) != 1 {
		t.Fatalf("the same broadcast must be visible to both sides: attack=%d defense=%d",
			len(room.AttackIntel), len(room.DefenseIntel))
	}
}

// awdTeamWorker simulates two AWD teammates: a defender that publishes a
// reusable attack vector and an attacker that consumes it.
type awdTeamWorker struct {
	mu              sync.Mutex
	sawAttackVector bool
	sawRaw          bool
	isolated        bool
}

func (w *awdTeamWorker) Run(ctx context.Context, input WorkerInput) (WorkerResult, error) {
	switch {
	case strings.Contains(input.Assignment.Objective, "detect"):
		time.Sleep(40 * time.Millisecond)
		if input.Team != nil {
			post := TeamPost{
				Kind: TeamPostExploitFound, Audience: VisibilityBroadcast,
				Text:      "payload X against /upload; webshell at /uploads/x.php",
				IntelKind: IntelAttackVector, ExploitableOnPeer: true,
				Raw: "10.0.0.9 - - POST /upload X-Payload: <?php eval($_POST[x]);?>",
			}
			line, _ := json.Marshal(post)
			if err := appendJSONLine(input.Team.PublishPath, line); err != nil {
				return WorkerResult{}, err
			}
		}
		time.Sleep(60 * time.Millisecond)
		return WorkerResult{
			Evidence: []EvidenceDraft{{Target: input.Assignment.Target, Summary: "defender log", Body: "raw log"}},
			Findings: []WorkerFinding{{Kind: FindingLead, Title: "payload seen", Target: input.Assignment.Target}},
		}, nil
	case strings.Contains(input.Assignment.Objective, "use"):
		if input.Team == nil {
			time.Sleep(250 * time.Millisecond)
			return WorkerResult{}, errNoTeamIntel
		}
		// Simulate a worker that keeps working and checks its inbox each turn.
		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			data, _ := os.ReadFile(input.Team.InboxPath)
			if strings.Contains(string(data), "payload X against /upload") {
				w.mu.Lock()
				w.sawAttackVector = true
				w.sawRaw = strings.Contains(string(data), "eval")
				w.mu.Unlock()
				return WorkerResult{
					Evidence: []EvidenceDraft{{Target: input.Assignment.Target, Summary: "peer attempt", Body: "tried payload X"}},
					Findings: []WorkerFinding{{Kind: FindingLead, Title: "peer exploit attempt", Target: input.Assignment.Target}},
				}, nil
			}
			select {
			case <-ctx.Done():
				return WorkerResult{}, ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		}
		return WorkerResult{}, errNoTeamIntel
	}
	return WorkerResult{}, errNoTeamIntel
}

var errNoTeamIntel = &teamIntelError{}

type teamIntelError struct{}

func (e *teamIntelError) Error() string { return "no reusable attack intel received" }

func runAWDComparison(t *testing.T, team TeamConfig) (*awdTeamWorker, *Store, string) {
	t.Helper()
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "hold and capture flags", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "service", Objective: "detect incoming payload", ObjectiveKind: ObjectiveKindDefend,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "peer-service", Objective: "use peer intel against peer service", ObjectiveKind: ObjectiveKindAttack,
	}); err != nil {
		t.Fatal(err)
	}
	worker := &awdTeamWorker{isolated: !team.Enabled}
	service := &WorkerService{Store: tl, Worker: worker, Team: team, MaxEvents: 50}
	if _, err := service.RunBatch(ctx, runID, "w", 2); err != nil {
		t.Fatalf("run batch: %v", err)
	}
	return worker, tl, runID
}

func TestDefenderAttackVectorUnlocksAttackerAssignment(t *testing.T) {
	worker, tl, runID := runAWDComparison(t, TeamConfig{
		Enabled: true, InboxInterval: 20 * time.Millisecond, BroadcastBudget: 4,
	})
	worker.mu.Lock()
	saw, sawRaw := worker.sawAttackVector, worker.sawRaw
	worker.mu.Unlock()
	if !saw {
		t.Fatal("the attacker assignment did not receive the defender's attack_vector before finishing")
	}
	if !sawRaw {
		t.Fatal("the attacker did not see the raw payload, only the interpretation")
	}
	ctx := context.Background()
	messages, err := tl.Messages(ctx, runID, MessageFilter{})
	if err != nil || len(messages) != 1 {
		t.Fatalf("messages = %+v, %v", messages, err)
	}
	if messages[0].IntelKind != IntelAttackVector || !messages[0].ExploitableOnPeer {
		t.Fatalf("attack intel flags lost: %+v", messages[0])
	}
	if len(messages[0].EvidenceIDs) == 0 {
		t.Fatal("raw observation was not attached as evidence")
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventEvidence}})
	if err != nil {
		t.Fatal(err)
	}
	rawKept := false
	for _, event := range events {
		if strings.Contains(event.Body, "eval($_POST") {
			rawKept = true
		}
	}
	if !rawKept {
		t.Fatal("raw log line must be admitted as evidence")
	}
	// Refute the interpretation: the raw evidence and the intel message remain.
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "planner", Kind: FindingCorrection, Title: "attack vector rejected",
		Summary: "rechecked; false positive", Target: "service", Status: StatusRejected,
		EvidenceIDs: messages[0].EvidenceIDs,
	}); err != nil {
		t.Fatal(err)
	}
	eventsAfter, err := tl.List(ctx, runID, Filter{Kinds: []string{EventEvidence}})
	if err != nil || len(eventsAfter) != len(events) {
		t.Fatalf("evidence changed after refutation: %d -> %d, %v", len(events), len(eventsAfter), err)
	}
	room, err := BuildWarRoom(ctx, tl, runID, TeamConfig{Enabled: true})
	if err != nil || len(room.AttackIntel) != 1 {
		t.Fatalf("intel message lost after refutation: %+v, %v", room.AttackIntel, err)
	}
	metrics, err := tl.TeamMetrics(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if metrics.Broadcasts != 1 || metrics.LatencySamples == 0 {
		t.Fatalf("metrics = %+v, want one broadcast and a cross-branch latency sample", metrics)
	}
}

func TestIsolatedWorkersDoNotSeeAttackVector(t *testing.T) {
	worker, _, _ := runAWDComparison(t, TeamConfig{})
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.sawAttackVector {
		t.Fatal("isolated baseline must not receive team intel")
	}
}

func TestStalledReportDoesNotTerminateWorker(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "slow but progressing"})
	if err != nil {
		t.Fatal(err)
	}
	worker := &slowCompletingWorker{delay: 600 * time.Millisecond}
	service := &WorkerService{
		Store: tl, Worker: worker,
		Team: TeamConfig{Enabled: true, InboxInterval: 20 * time.Millisecond, IdleReportAfter: 150 * time.Millisecond},
	}
	if ran, err := service.RunOnce(ctx, runID, "w"); err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	messages, err := tl.Messages(ctx, runID, MessageFilter{Kinds: []string{TeamPostStalled}})
	if err != nil || len(messages) == 0 {
		t.Fatalf("expected a stalled report: %+v, %v", messages, err)
	}
	if !strings.Contains(messages[0].Text, "Not terminated") && !strings.Contains(messages[0].Text, "not terminated") {
		t.Fatalf("stalled report must say it is not a termination: %q", messages[0].Text)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(done) != 1 || done[0].ID != assignment.ID {
		t.Fatalf("a stalled report must not kill or fail the worker: done=%+v, %v", done, err)
	}
}

func TestCapturedFlagsListsVerbatimForHumanVerification(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	evidence, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "w1", Kind: EventEvidence,
		Summary: "tool output", Body: "console: flag{Th1s_Is_A_Flag}; second: FLAG{second_one}",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w1", Kind: FindingResult, Title: "captured",
		Summary: "got it", Target: "t", FactKind: "flag",
		Data:        map[string]string{"flag": "FLAG{second_one}"},
		EvidenceIDs: []string{evidence.ID},
	}); err != nil {
		t.Fatal(err)
	}
	flags, err := tl.CapturedFlags(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(flags, ",")
	if !strings.Contains(joined, "flag{Th1s_Is_A_Flag}") || !strings.Contains(joined, "FLAG{second_one}") {
		t.Fatalf("flags = %v, want both verbatim strings", flags)
	}
}

type slowCompletingWorker struct {
	delay time.Duration
}

func (w *slowCompletingWorker) Run(context.Context, WorkerInput) (WorkerResult, error) {
	time.Sleep(w.delay)
	return WorkerResult{
		Findings: []WorkerFinding{{Kind: FindingLead, Title: "slow lead", Target: "t"}},
	}, nil
}

// A private team_post's raw observation must stay in the recipient-scoped
// private evidence table. It must never become a main-timeline event, so the
// planner (which reads List/Search) and every other worker cannot see it.
func TestPrivateRawNeverReachesMainTimeline(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	cfg := TeamConfig{Enabled: true, InboxInterval: 20 * time.Millisecond}
	sender, err := startTeamSession(ctx, tl, cfg, runID, "w1", "a1")
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close(false)
	recipient, err := startTeamSession(ctx, tl, cfg, runID, "w2", "a2")
	if err != nil {
		t.Fatal(err)
	}
	defer recipient.Close(false)

	raw := "mysql://root:S3cr3t@10.0.0.5:3306"
	post, _ := json.Marshal(TeamPost{
		Kind: TeamPostCredential, Audience: VisibilityPrivate, To: "w2",
		Text: "db creds in raw", Raw: raw,
	})
	if err := appendJSONLine(sender.channel.PublishPath, post); err != nil {
		t.Fatal(err)
	}

	var message Message
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		messages, err := tl.Messages(ctx, runID, MessageFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) == 1 {
			message = messages[0]
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if message.ID == "" {
		t.Fatal("private message was not committed")
	}
	if len(message.EvidenceIDs) != 1 {
		t.Fatalf("private raw evidence ids = %+v", message.EvidenceIDs)
	}
	privateID := message.EvidenceIDs[0]

	// The planner and other workers read the main event timeline.
	events, err := tl.List(ctx, runID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.Contains(event.Body, raw) {
			t.Fatalf("private raw leaked into the main timeline: %+v", event)
		}
	}
	search, err := tl.SearchTimeline(ctx, runID, SearchQuery{Text: "S3cr3t"})
	if err != nil {
		t.Fatal(err)
	}
	if search.Totals.Events != 0 || search.Totals.Findings != 0 {
		t.Fatalf("planner search found private raw: %+v", search)
	}
	room, err := BuildWarRoom(ctx, tl, runID, TeamConfig{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(room.Text()+room.WorkerText(), raw) {
		t.Fatal("private raw leaked into the war room")
	}

	// The recipient can still resolve it; another worker and the public event
	// lookup cannot.
	if found, err := tl.PrivateEvidenceForRecipient(ctx, runID, "w2", []string{privateID}); err != nil || found[privateID].Body != raw {
		t.Fatalf("recipient cannot read private raw: %+v, %v", found, err)
	}
	if found, _ := tl.PrivateEvidenceForRecipient(ctx, runID, "w3", []string{privateID}); len(found) != 0 {
		t.Fatalf("another worker read private raw: %+v", found)
	}
	if found, _ := tl.eventsByIDMap(ctx, runID, []string{privateID}); len(found) != 0 {
		t.Fatalf("private raw was resolvable as a public event: %+v", found)
	}

	// The addressed worker's inbox carries the raw observation.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(recipient.channel.InboxPath)
		if err == nil && strings.Contains(string(data), raw) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("recipient inbox never received the private raw observation: %s", mustReadFile(recipient.channel.InboxPath))
}

func mustReadFile(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}
