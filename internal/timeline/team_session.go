package timeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/guaidao2/nullbyte/internal/agent"
	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/store"
)

// TeamChannel is the side-channel contract between the dispatcher and one
// worker. The parent process creates both files. The worker appends a line to
// PublishPath when it calls team_post; the parent commits that line to the
// timeline. The parent appends broadcasts and addressed private messages to
// InboxPath; the worker drains it at the start of its next model iteration.
//
// InboxPath and PublishPath are files, not DB handles, so the child worker
// still never writes the timeline directly.
type TeamChannel struct {
	RunID        string `json:"runId"`
	WorkerID     string `json:"workerId"`
	AssignmentID string `json:"assignmentId"`
	InboxPath    string `json:"inboxPath"`
	PublishPath  string `json:"publishPath"`
	// AckPath is the worker's private-mail acknowledgement stream. The worker
	// appends {id,seq,recipient} only after the private entry is rendered into
	// its model-visible inbox message.
	AckPath string `json:"ackPath,omitempty"`
	// ProgressPath is touched by the worker on every tool call. The parent uses
	// it only to decide when to report a stall; it never terminates the worker.
	ProgressPath string `json:"progressPath,omitempty"`
	MaxPostRunes int    `json:"maxPostRunes,omitempty"`
}

const (
	teamInboxFileName    = "team-inbox.jsonl"
	teamPublishFileName  = "team-publish.jsonl"
	teamProgressFileName = "team-progress.txt"
	teamAckFileName      = "team-ack.jsonl"
)

// teamSession is the parent half of the side channel. One session exists per
// running assignment. Its small polling loop commits published posts and pumps
// new broadcasts into the worker's inbox.
type teamSession struct {
	store   *Store
	cfg     TeamConfig
	channel *TeamChannel
	dir     string

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	publishOffset int64
	inboxOffset   int64
	ackOffset     int64
	cursor        int64

	pendingBroadcast []Message
	inboxedPrivate   map[string]bool
	heldPrivateLocks map[string]*sync.Mutex
	claimOwner       string
	deliveredDomains map[string]map[string]bool

	progressOffset int64
	lastProgress   time.Time
	idleReported   bool
}

// startTeamSession creates the side-channel files and starts the pump. It
// returns (nil, nil) when team ops are disabled, so the isolated baseline keeps
// running with no extra files or goroutines.
func startTeamSession(parent context.Context, st *Store, cfg TeamConfig, runID, workerID, assignmentID string) (*teamSession, error) {
	cfg = cfg.normalized()
	if !cfg.Enabled || st == nil {
		return nil, nil
	}
	// Per-run scratch directory: the files are 0600 and the directories 0700,
	// but that is hygiene only. Workers run as the same OS user as the parent,
	// so this does not isolate a malicious worker; it only keeps unrelated
	// runs and other local users from casually reading the side channel. See
	// docs/TEAM_OPS.md.
	base := filepath.Join(os.TempDir(), "nullbyte-team")
	runDir := filepath.Join(base, safeTeamPathComponent(runID))
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return nil, fmt.Errorf("timeline: team scratch dir: %w", err)
	}
	dir, err := os.MkdirTemp(runDir, "assignment-")
	if err != nil {
		return nil, fmt.Errorf("timeline: team scratch dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("timeline: team scratch dir: %w", err)
	}
	ackPath := filepath.Join(runDir, "acks-"+safeTeamPathComponent(workerID)+".jsonl")
	ackFile, ackErr := os.OpenFile(ackPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if ackErr != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("timeline: team ack file: %w", ackErr)
	}
	_ = ackFile.Close()
	_ = os.Chmod(ackPath, 0o600)
	channel := &TeamChannel{
		RunID: runID, WorkerID: workerID, AssignmentID: assignmentID,
		InboxPath:    filepath.Join(dir, teamInboxFileName),
		PublishPath:  filepath.Join(dir, teamPublishFileName),
		ProgressPath: filepath.Join(dir, teamProgressFileName),
		AckPath:      ackPath,
		MaxPostRunes: cfg.MaxPostRunes,
	}
	for _, path := range []string{channel.InboxPath, channel.PublishPath, channel.ProgressPath} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return nil, fmt.Errorf("timeline: team side-channel: %w", err)
		}
		// WriteFile honours the umask; chmod pins 0600 regardless of it.
		if err := os.Chmod(path, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return nil, fmt.Errorf("timeline: team side-channel permissions: %w", err)
		}
	}
	cursor, err := st.MaxMessageSeq(parent, runID)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	session := &teamSession{
		store: st, cfg: cfg, channel: channel, dir: dir,
		ctx: ctx, cancel: cancel, done: make(chan struct{}),
		cursor:           cursor,
		deliveredDomains: map[string]map[string]bool{},
		inboxedPrivate:   map[string]bool{},
		heldPrivateLocks: map[string]*sync.Mutex{},
		lastProgress:     time.Now(),
	}
	go session.loop()
	return session, nil
}

// Input is the JSON-safe handle written into the worker task file.
func (s *teamSession) Input() *TeamChannel {
	if s == nil {
		return nil
	}
	return s.channel
}

func (s *teamSession) loop() {
	defer close(s.done)
	ticker := time.NewTicker(s.cfg.InboxInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.flushPublish(s.ctx)
			s.deliver(s.ctx)
			s.checkIdle(s.ctx)
		}
	}
}

// checkIdle posts a stalled broadcast when the worker has shown no tool or
// message progress for the configured window. It never cancels or kills the
// worker: the planner decides whether to stop, swap, downgrade or wrap up.
func (s *teamSession) checkIdle(ctx context.Context) {
	window := s.cfg.IdleReportAfter
	if window <= 0 {
		return
	}
	if info, err := os.Stat(s.channel.ProgressPath); err == nil && info.Size() != s.progressOffset {
		s.progressOffset = info.Size()
		s.lastProgress = time.Now()
		s.idleReported = false
	}
	idle := time.Since(s.lastProgress)
	if idle < window || s.idleReported {
		return
	}
	_, err := s.store.PostMessage(ctx, Message{
		RunID: s.channel.RunID, Actor: "team-monitor",
		AssignmentID: s.channel.AssignmentID, Kind: TeamPostStalled,
		Visibility: VisibilityBroadcast, Domain: MessageDomain(TeamPostStalled),
		Text: fmt.Sprintf("worker %s (assignment %s) has had no tool or message progress for %s; not terminated — planner decides",
			s.channel.WorkerID, s.channel.AssignmentID, idle.Round(time.Second)),
	})
	if err == nil {
		s.idleReported = true
	}
}

// Close flushes any last posts, applies the routing-weight feedback for this
// assignment's outcome, and removes the scratch directory. Trust changes are
// best-effort: they may only reorder attention, so a failure is not fatal.
func (s *teamSession) Close(success bool) {
	if s == nil {
		return
	}
	s.cancel()
	<-s.done
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s.flushPublish(ctx)
	ackErr := s.flushAcks(ctx)
	if ackErr != nil {
		s.note("private ack deferred at close: " + ackErr.Error())
	}
	_ = s.store.ReleasePrivateClaims(ctx, s.channel.RunID, s.claimOwner)
	s.applyTrustFeedback(ctx, success)
	s.releasePrivateLocks()
	if ackErr == nil {
		_ = os.RemoveAll(s.dir)
	}
}

// flushPublish reads complete new lines from the worker's publish file and
// commits each one. Partial lines stay buffered in the file until completed.
func (s *teamSession) flushPublish(ctx context.Context) {
	data, err := os.ReadFile(s.channel.PublishPath)
	if err != nil {
		return
	}
	if int64(len(data)) < s.publishOffset {
		// The file should only grow; treat shrinkage as a new stream.
		s.publishOffset = 0
	}
	if int64(len(data)) <= s.publishOffset {
		return
	}
	chunk := data[s.publishOffset:]
	lastNewline := bytes.LastIndexByte(chunk, '\n')
	if lastNewline < 0 {
		return
	}
	complete := chunk[:lastNewline+1]
	s.publishOffset += int64(len(complete))
	for _, raw := range bytes.Split(complete, []byte{'\n'}) {
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		s.handlePost(ctx, line)
	}
}

func (s *teamSession) handlePost(ctx context.Context, line []byte) {
	var post TeamPost
	if err := json.Unmarshal(line, &post); err != nil {
		s.note("team_post rejected: invalid JSON: " + err.Error())
		return
	}
	var err error
	post, err = ValidateTeamPost(post, s.cfg.MaxPostRunes)
	if err != nil {
		s.note("team_post rejected: " + err.Error())
		return
	}
	evidence := []string{}
	if len(post.Evidence) > 0 {
		// The message cites evidence under the same rule as a finding: each id
		// must resolve to a real EventEvidence event on this run. A message, a
		// finding event or a dangling id is dropped, which leaves the post
		// unverified instead of laundering a claim through a non-evidence row.
		facts, lookupErr := s.store.evidenceFactsForFindings(ctx, s.channel.RunID, nil, post.Evidence)
		if lookupErr != nil {
			s.note("team_post rejected: evidence lookup failed: " + lookupErr.Error())
			return
		}
		for _, id := range post.Evidence {
			event, ok := facts.events[clean(id)]
			if ok && event.Kind == EventEvidence {
				evidence = append(evidence, event.ID)
			}
		}
	}
	// Raw observation gets an immutable record before the interpretation is
	// posted. A broadcast raw is public evidence on the main timeline. A
	// private raw stays in recipient-scoped private evidence: the planner and
	// other workers must never be able to read it through the timeline tool.
	if post.Raw != "" {
		if post.Audience == VisibilityPrivate {
			private, privateErr := s.store.AppendPrivateEvidence(ctx, PrivateEvidence{
				RunID: s.channel.RunID, Actor: s.channel.WorkerID,
				AssignmentID: s.channel.AssignmentID, Recipient: post.To,
				Summary: "team_post private raw observation", Body: post.Raw,
			})
			if privateErr != nil {
				s.note("team_post rejected: private raw evidence write failed: " + privateErr.Error())
				return
			}
			evidence = append(evidence, private.ID)
		} else {
			event, evidenceErr := s.store.Append(ctx, Event{
				RunID: s.channel.RunID, Actor: s.channel.WorkerID, Kind: EventEvidence,
				AssignmentID: s.channel.AssignmentID,
				Target:       "", Summary: "team_post raw observation", Body: post.Raw,
			})
			if evidenceErr != nil {
				s.note("team_post rejected: raw evidence write failed: " + evidenceErr.Error())
				return
			}
			evidence = append(evidence, event.ID)
		}
	}
	if post.Kind == TeamPostFindingClaim && len(evidence) == 0 {
		s.note("team_post rejected: finding_claim cites no existing evidence id; write it as a finding via task_result instead")
		return
	}
	if post.IntelKind == IntelAttackVector && len(evidence) == 0 {
		s.note("team_post rejected: attack_vector must carry a raw observation")
		return
	}
	message, err := s.store.PostMessage(ctx, Message{
		RunID: s.channel.RunID, Actor: s.channel.WorkerID,
		AssignmentID: s.channel.AssignmentID, Kind: post.Kind,
		Visibility: post.Audience, Recipient: post.To, Text: post.Text,
		EvidenceIDs: evidence, IntelKind: post.IntelKind,
		ExploitableOnPeer: post.ExploitableOnPeer,
	})
	if err != nil {
		s.note("team_post rejected: " + err.Error())
		return
	}
	s.lastProgress = time.Now()
	s.idleReported = false
	// A finding_claim is only a request for adjudication. The store never turns
	// it into a finding; that requires a worker/planner result with evidence.
	if message.Kind == TeamPostFindingClaim {
		s.note("finding_claim recorded as a coordination claim; it is not a finding until adjudicated with evidence")
	}
}

// deliver pulls new messages and appends them to the worker's inbox. Private
// messages are delivered to their recipient only; broadcasts are paced through
// the broadcast budget by attention score. Messages that do not win a slot stay
// pending and are reconsidered next window, never dropped.
func (s *teamSession) deliver(ctx context.Context) {
	if s.claimOwner == "" {
		s.claimOwner = fmt.Sprintf("%s-%d", s.channel.WorkerID, time.Now().UnixNano())
	}
	_ = s.store.RenewPrivateClaims(ctx, s.channel.RunID, s.claimOwner)
	if err := s.flushAcks(ctx); err != nil {
		s.note("private ack deferred: " + err.Error())
	}
	messages, err := s.store.Messages(ctx, s.channel.RunID, MessageFilter{AfterSeq: s.cursor})
	if err != nil {
		return
	}
	if len(messages) > 0 {
		s.cursor = messages[len(messages)-1].Seq
	}
	for _, message := range messages {
		if message.Actor == s.channel.WorkerID {
			continue
		}
		if message.Kind == TeamPostStalled && message.AssignmentID == s.channel.AssignmentID {
			// Do not show a worker the stall report about itself.
			continue
		}
		if message.Visibility == VisibilityBroadcast {
			s.pendingBroadcast = append(s.pendingBroadcast, message)
		}
	}
	trust, err := s.store.TrustTable(ctx, s.channel.RunID)
	if err != nil {
		trust = TrustTable{}
	}
	// Private mail is never subject to the broadcast budget; it is addressed.
	// It has its own durable delivered ledger, queried independently of the
	// broadcast cursor so offline recipients get it in their next session.
	privates, err := s.store.UndeliveredPrivateMessages(ctx, s.channel.RunID,
		[]string{s.channel.WorkerID, s.channel.AssignmentID}, s.channel.WorkerID,
		teamDeliveryMaxPerInboxWindow)
	if err == nil {
		if s.inboxedPrivate == nil {
			s.inboxedPrivate = map[string]bool{}
		}
		if s.heldPrivateLocks == nil {
			s.heldPrivateLocks = map[string]*sync.Mutex{}
		}
		for _, message := range privates {
			if s.inboxedPrivate[message.ID] {
				continue
			}
			if len(s.inboxedPrivate) >= teamDeliveryMaxPerInboxWindow {
				break
			}
			lockKey := clean(s.channel.RunID) + "/" + clean(message.Recipient)
			if s.heldPrivateLocks[lockKey] == nil {
				lock := privateMailLock(s.channel.RunID, message.Recipient)
				if !lock.TryLock() {
					// Another live session for this recipient owns delivery.
					continue
				}
				s.heldPrivateLocks[lockKey] = lock
			}
			claimed, claimErr := s.store.ClaimPrivateMessage(ctx, s.channel.RunID, message.Recipient, message.Seq, s.claimOwner, privateMailClaimTTL)
			if claimErr != nil || !claimed {
				continue
			}
			if s.pushInbox(ctx, message, trust) {
				s.inboxedPrivate[message.ID] = true
			} else {
				_ = s.store.ReleasePrivateClaim(ctx, s.channel.RunID, message.Recipient, message.Seq, s.claimOwner)
				break
			}
		}
	}
	// Human hints bypass the broadcast budget: they are operator guidance and
	// must reach every active session in the next inbox window. Regular
	// broadcasts still compete for slots through attention scoring.
	var hints, broadcasts []Message
	for _, message := range s.pendingBroadcast {
		if message.Kind == TeamPostHint {
			hints = append(hints, message)
			continue
		}
		broadcasts = append(broadcasts, message)
	}
	for _, message := range hints {
		s.pushInbox(ctx, message, trust)
	}
	selected, rest := SelectBroadcasts(broadcasts, s.cfg.BroadcastBudget, trust)
	s.pendingBroadcast = rest
	for _, message := range selected {
		s.pushInbox(ctx, message, trust)
	}
}

func (s *teamSession) pushInbox(ctx context.Context, message Message, trust TrustTable) bool {
	entry := InboxEntry{
		ID: message.ID, Seq: message.Seq, TS: message.TS, From: message.Actor, Kind: message.Kind,
		Text: message.Text, Evidence: message.EvidenceIDs,
		Trust:             trust.TrustWeight(message.Actor, message.Domain),
		IntelKind:         message.IntelKind,
		ExploitableOnPeer: message.ExploitableOnPeer,
		Unverified:        message.Unverified,
		EvidenceBacked:    message.EvidenceBacked,
	}
	if message.Visibility == VisibilityPrivate {
		entry.Recipient = message.Recipient
	}
	if len(message.EvidenceIDs) > 0 {
		// Prefer the private raw across ALL cited ids: handlePost appends public
		// evidence first and the private raw last, so truncating to [:1] here
		// used to hide the private raw from its intended recipient.
		if message.Visibility == VisibilityPrivate {
			// Private raw observations live in their own table; only the
			// addressed worker may resolve them.
			for _, recipient := range []string{s.channel.WorkerID, s.channel.AssignmentID} {
				private, err := s.store.PrivateEvidenceForRecipient(ctx, s.channel.RunID, recipient, message.EvidenceIDs)
				if err != nil {
					continue
				}
				// Map iteration order is not stable; resolve in citation order
				// so the first private raw the sender cited is the preview.
				for _, id := range message.EvidenceIDs {
					item, ok := private[id]
					if !ok {
						continue
					}
					if raw := strings.TrimSpace(item.Body); raw != "" {
						entry.EvidenceText = clipText(raw, 600)
						break
					}
				}
				if entry.EvidenceText != "" {
					break
				}
			}
		}
		if entry.EvidenceText == "" {
			if events, err := s.store.eventsByIDMap(ctx, s.channel.RunID, message.EvidenceIDs); err == nil {
				for _, id := range message.EvidenceIDs {
					event, ok := events[id]
					if !ok {
						continue
					}
					raw := strings.TrimSpace(event.Body)
					if raw == "" {
						raw = strings.TrimSpace(event.Summary)
					}
					if raw != "" {
						// A preview may point at a legacy finding/message event
						// cited as evidence. It is never raw evidence, so the
						// display layer marks it; the stored text is untouched.
						if event.Kind != EventEvidence || event.Unverified {
							raw = findingUnverifiedLabel + raw
						}
						entry.EvidenceText = clipText(raw, 600)
						break
					}
				}
			}
		}
	}
	if err := s.appendInbox(entry); err != nil {
		return false
	}
	if message.Visibility != VisibilityPrivate {
		// Legacy delivery receipts are only backfilled for old private mail;
		// private delivery is recorded by the ack ledger instead.
		_ = s.store.RecordDelivery(ctx, s.channel.RunID, s.channel.AssignmentID, message.ID)
	}
	if message.Visibility == VisibilityBroadcast {
		if s.deliveredDomains[message.Actor] == nil {
			s.deliveredDomains[message.Actor] = map[string]bool{}
		}
		s.deliveredDomains[message.Actor][message.Domain] = true
	}
	return true
}

func (s *teamSession) note(text string) {
	_ = s.appendInbox(InboxEntry{Kind: "system", Text: text})
}

func (s *teamSession) appendInbox(entry InboxEntry) error {
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	return appendJSONLine(s.channel.InboxPath, line)
}

// applyTrustFeedback nudges the routing weight of every source this assignment
// actually received a broadcast from. A successful assignment raises its
// sources' attention slightly; a failed one lowers it slightly more. The
// weight never changes whether a fact is admitted or a verdict is reached.
func (s *teamSession) applyTrustFeedback(ctx context.Context, success bool) {
	delta := trustFailureDelta
	if success {
		delta = trustSuccessDelta
	}
	for source, domains := range s.deliveredDomains {
		for domain := range domains {
			_ = s.store.BumpTrust(ctx, s.channel.RunID, source, domain, delta)
		}
	}
}

// safeTeamPathComponent turns a run id into one safe directory name: only
// letters, digits, dash and underscore, with no traversal and no empty result.
func safeTeamPathComponent(value string) string {
	return store.SafeTeamPathComponent(value)
}

func appendJSONLine(path string, line []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Write(append(line, '\n')); err != nil {
		return err
	}
	return nil
}

// teamClient is the worker half of the side channel. It validates locally (so
// a bad post is rejected without a round trip), appends to the publish file,
// and drains the parent-maintained inbox before each model iteration.
type teamClient struct {
	channel *TeamChannel
	mu      sync.Mutex
	offset  int64
	// listRoster is wired by AgentWorker when a live timeline store is
	// available. It returns only active assignment/worker/objective summaries.
	listRoster func(context.Context) (string, error)
}

func newTeamClient(channel *TeamChannel) *teamClient {
	if channel == nil || strings.TrimSpace(channel.PublishPath) == "" {
		return nil
	}
	return &teamClient{channel: channel}
}

func (c *teamClient) post(_ context.Context, post TeamPost) (string, error) {
	if c == nil {
		return "", fmt.Errorf("team_post: team ops are not enabled for this assignment")
	}
	post, err := ValidateTeamPost(post, c.channel.MaxPostRunes)
	if err != nil {
		return "", fmt.Errorf("team_post: %w", err)
	}
	line, err := json.Marshal(post)
	if err != nil {
		return "", fmt.Errorf("team_post: encode: %w", err)
	}
	if err := appendJSONLine(c.channel.PublishPath, line); err != nil {
		return "", fmt.Errorf("team_post: publish: %w", err)
	}
	c.touchProgress()
	return fmt.Sprintf("team_post sent: %s (%s)", post.Kind, post.Audience), nil
}

// touchProgress records one worker-side activity marker. It is only used for
// stall reporting, never as a deadline.
func (c *teamClient) touchProgress() {
	if c == nil || strings.TrimSpace(c.channel.ProgressPath) == "" {
		return
	}
	_ = appendJSONLine(c.channel.ProgressPath, []byte("tick"))
}

// drainInbox returns one user message with every new inbox entry, or nil when
// nothing arrived. The caller injects it at the start of the next iteration.
func (c *teamClient) drainInbox() []llm.Message {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	data, err := os.ReadFile(c.channel.InboxPath)
	if err != nil || int64(len(data)) <= c.offset {
		return nil
	}
	if int64(len(data)) < c.offset {
		c.offset = 0
	}
	chunk := data[c.offset:]
	lastNewline := bytes.LastIndexByte(chunk, '\n')
	if lastNewline < 0 {
		return nil
	}
	chunk = chunk[:lastNewline+1]
	c.offset += int64(len(chunk))
	var hints, privates, others []InboxEntry
	for _, raw := range bytes.Split(chunk, []byte{'\n'}) {
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		var entry InboxEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		switch {
		case entry.Kind == TeamPostHint:
			hints = append(hints, entry)
		case entry.Recipient != "":
			privates = append(privates, entry)
		default:
			others = append(others, entry)
		}
	}
	if len(hints) == 0 && len(privates) == 0 && len(others) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("## Team inbox (new since your last turn)\n")
	render := func(entry InboxEntry) {
		switch entry.Kind {
		case "system":
			b.WriteString("- system: " + clipText(entry.Text, 300) + "\n")
		case TeamPostHint:
			guidance := strings.TrimPrefix(entry.Text, HintBroadcastPrefix)
			b.WriteString("- [human/hint] human guidance, not evidence. " +
				clipText(guidance, hardMaxTeamPostRunes) + "\n")
		default:
			intel := ""
			if entry.IntelKind != "" {
				intel = "/" + entry.IntelKind
				if entry.ExploitableOnPeer {
					intel += " (exploitable on peer)"
				}
			}
			marker := ""
			if entry.Unverified {
				marker = findingUnverifiedLabel
			}
			fmt.Fprintf(&b, "- [%s/%s%s] %s%s%s\n", entry.From, entry.Kind, intel, marker,
				clipText(entry.Text, DefaultTeamPostMaxRunes), evidenceSuffix(entry.Evidence))
			if entry.EvidenceText != "" {
				b.WriteString("  raw evidence: " + clipText(entry.EvidenceText, 600) + "\n")
			}
		}
	}
	// Hints are operator guidance and are never dropped by the 20-entry display
	// cap or by ordinary mail that arrived earlier in the same window.
	for _, entry := range hints {
		render(entry)
	}
	// Private mail is delivered at most 50 per window; render its own window
	// independently so the ordinary 20-entry display cap can never mark mail
	// delivered that the worker never saw.
	var acked []privateAck
	for i, entry := range privates {
		if i >= teamDeliveryMaxPerInboxWindow {
			break
		}
		render(entry)
		if entry.ID != "" && entry.Seq > 0 && entry.Recipient != "" {
			acked = append(acked, privateAck{ID: entry.ID, Seq: entry.Seq, Recipient: entry.Recipient})
		}
	}
	shown := 0
	for _, entry := range others {
		if shown >= 20 {
			break
		}
		shown++
		render(entry)
	}
	b.WriteString("Use these as leads only, not as evidence. A claim becomes a finding only when you restate it with raw evidence in task_result.\n")
	c.ackPrivate(acked)
	return []llm.Message{{Role: "user", Content: b.String()}}
}

// ackPrivate records private entries only after they were rendered into the
// message the model will see. The parent marks them delivered from this stream.
func (c *teamClient) ackPrivate(acks []privateAck) {
	if c == nil || c.channel == nil || strings.TrimSpace(c.channel.AckPath) == "" {
		return
	}
	for _, ack := range acks {
		line, err := json.Marshal(ack)
		if err != nil {
			continue
		}
		if err := appendJSONLine(c.channel.AckPath, line); err != nil {
			return
		}
	}
}

// teamExecutor adds the team_post tool to a worker's registry. It sits beside
// task_result and never touches the timeline directly.
type teamExecutor struct {
	base   *workerExecutor
	client *teamClient
}

func (e *teamExecutor) Specs() []llm.ToolSpec {
	specs := append([]llm.ToolSpec{}, e.base.Specs()...)
	specs = append(specs, teamPostSpec(), teamListSpec())
	return specs
}

func (e *teamExecutor) Execute(ctx context.Context, call llm.ToolCall) (string, error) {
	e.client.touchProgress()
	if call.Name == "team_post" {
		var post TeamPost
		if err := decodeJSONObjectStrict(string(call.Arguments), &post); err != nil {
			return "", fmt.Errorf("team_post: invalid JSON, retry with one valid object: %w", err)
		}
		return e.client.post(ctx, post)
	}
	if call.Name == "team_list" {
		if e.client.listRoster == nil {
			return "", fmt.Errorf("team_list: roster is not available")
		}
		return e.client.listRoster(ctx)
	}
	return e.base.Execute(ctx, call)
}

func (e *teamExecutor) ExecuteWithImages(ctx context.Context, call llm.ToolCall) (string, []llm.Image, error) {
	e.client.touchProgress()
	if call.Name == "team_post" || call.Name == "team_list" {
		out, err := e.Execute(ctx, call)
		return out, nil, err
	}
	return e.base.ExecuteWithImages(ctx, call)
}

func teamPostSpec() llm.ToolSpec {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"kind": map[string]any{
				"type": "string",
				"enum": []string{TeamPostCredential, TeamPostBridge, TeamPostDeadEnd, TeamPostFindingClaim, TeamPostAsk,
					TeamPostServiceHit, TeamPostExploitFound, TeamPostOpponentPatched, TeamPostFlagFormat, TeamPostScore},
				"description": "credential=usable secret, bridge=cross-branch connection/internal address, " +
					"dead_end=this path is exhausted, finding_claim=a claim that needs adjudication (must cite evidence), ask=question to teammates, " +
					"service_hit=defender: our service was hit/needs repair, exploit_found=attacker: a working hole, " +
					"opponent_patched=the opponent patched, flag_format=observed flag format, score=round score change",
			},
			"text": map[string]any{"type": "string", "description": "one short signal; a report will be rejected"},
			"intelKind": map[string]any{
				"type":        "string",
				"enum":        []string{"", IntelAttackVector, IntelPatch, IntelCredential, IntelDeadEnd, IntelFlag, IntelAsk},
				"description": "adjudicable meaning; attack_vector + exploitableOnPeer is the highest-priority reusable intel",
			},
			"exploitableOnPeer": map[string]any{
				"type":        "boolean",
				"description": "true when the same service image on peer teams is likely vulnerable (time-sensitive)",
			},
			"raw": map[string]any{
				"type":        "string",
				"description": "raw observation behind the intel (log line, payload, path); stored as immutable evidence",
			},
			"evidence": map[string]any{
				"type": "array", "items": map[string]any{"type": "string"},
				"description": "existing timeline event ids that support the claim",
			},
			"audience": map[string]any{
				"type": "string", "enum": []string{VisibilityBroadcast, VisibilityPrivate},
				"description": "broadcast reaches every teammate and the planner; private reaches only `to`",
			},
			"to": map[string]any{"type": "string", "description": "recipient worker or assignment id (private only)"},
		},
		"required": []string{"kind", "text"},
	}
	raw, _ := json.Marshal(schema)
	return llm.ToolSpec{
		Name: "team_post",
		Description: "Share one short mid-assignment signal with the team. Use it as soon as you find a credential, " +
			"a cross-branch bridge, or that a path is dead; do not wait for task_result. Does not turn a claim into a finding.",
		Parameters: raw,
	}
}

// teamRosterText renders only active assignment/worker/objective summaries for
// team_list. It never reads private evidence or message content.
func teamRosterText(ctx context.Context, st *Store, runID string) (string, error) {
	active, err := st.Assignments(ctx, runID, AssignmentRunning)
	if err != nil {
		return "", err
	}
	type rosterItem struct {
		AssignmentID string `json:"assignmentId"`
		Worker       string `json:"worker,omitempty"`
		Objective    string `json:"objective"`
		Target       string `json:"target,omitempty"`
	}
	items := make([]rosterItem, 0, len(active))
	for _, assignment := range active {
		items = append(items, rosterItem{
			AssignmentID: assignment.ID, Worker: assignment.Worker,
			Objective: assignment.Objective, Target: assignment.Target,
		})
	}
	raw, err := json.Marshal(map[string]any{"active": items})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func teamListSpec() llm.ToolSpec {
	raw, _ := json.Marshal(map[string]any{"type": "object", "properties": map[string]any{}})
	return llm.ToolSpec{
		Name: "team_list",
		Description: "List the currently active assignments and worker ids in this run, with objective/target summaries. " +
			"Read-only; use it before sending a private team_post to pick a live recipient. It never returns private message content.",
		Parameters: raw,
	}
}

// interface assertions keep the wiring honest at compile time.
var _ agent.Executor = (*teamExecutor)(nil)
var _ agent.ImageExecutor = (*teamExecutor)(nil)
