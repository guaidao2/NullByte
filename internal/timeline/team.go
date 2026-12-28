package timeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/guaidao2/nullbyte/internal/store"
)

// Team-ops message kinds. A message is a coordination signal, never a finding:
// the adjudication path stays Store.AddFinding plus the existing status/verdict
// semantics.
const (
	TeamPostCredential   = "credential"
	TeamPostBridge       = "bridge"
	TeamPostDeadEnd      = "dead_end"
	TeamPostFindingClaim = "finding_claim"
	TeamPostAsk          = "ask"
	// AWD signals. A defender reports a hit or an observed incoming payload; an
	// attacker reports a working exploit or that the opponent patched.
	TeamPostServiceHit      = "service_hit"
	TeamPostExploitFound    = "exploit_found"
	TeamPostOpponentPatched = "opponent_patched"
	TeamPostFlagFormat      = "flag_format"
	TeamPostScore           = "score"
	// TeamPostStalled is emitted by the dispatcher when a worker stops making
	// progress. It is a report, never an automatic termination.
	TeamPostStalled = "stalled"
	// TeamPostHint is a human guidance broadcast injected by the hint API so a
	// worker that is already running sees it in the next inbox window. It is
	// guidance, never evidence, and only the human hint endpoint writes it.
	TeamPostHint = "hint"
)

// HintBroadcastPrefix is prepended to the team broadcast created by the human
// hint endpoint. The prefix is repeated in the inbox renderer so the "not
// evidence" status survives any consumer that only shows the text.
const HintBroadcastPrefix = "Human hint (guidance, not evidence): "

// Intel kinds are the adjudicable meaning of a team message. A message is
// still not a finding: intel is a lead that must be restated with evidence
// before it becomes a verdict.
const (
	IntelAttackVector = "attack_vector"
	IntelPatch        = "patch"
	IntelCredential   = "credential"
	IntelDeadEnd      = "dead_end"
	IntelFlag         = "flag"
	IntelAsk          = "ask"
)

const (
	teamPostMaxRawRunes = 4000
	// DefaultIdleReportAfter is how long a worker may show no tool/message
	// progress before the dispatcher posts a stalled broadcast. It only
	// reports; the planner decides whether to stop, swap, downgrade or wrap up.
	DefaultIdleReportAfter = 5 * time.Minute
)

// Message visibility. A private message is delivered only to its recipient and
// is excluded from the planner's war room. A broadcast occupies a scarce
// broadcast slot in the war room and in every other worker's inbox.
const (
	VisibilityBroadcast = "broadcast"
	VisibilityPrivate   = "private"
)

// Defaults for the team-ops layer. Every timeout/limit is overridable through
// config; these are only fallbacks so a directly constructed Service still
// behaves and so tests do not depend on a config file.
const (
	DefaultTeamPostMaxRunes       = 280
	DefaultTeamBroadcastBudget    = 4
	DefaultTeamWarRoomLimit       = 8
	DefaultTeamInboxInterval      = 200 * time.Millisecond
	DefaultTrustWeight            = 0.5
	MinTrustWeight                = 0.05
	MaxTrustWeight                = 1.0
	trustSuccessDelta             = 0.05
	trustFailureDelta             = -0.08
	maxTeamPostLines              = 6
	hardMaxTeamPostRunes          = 1000
	teamWarRoomScanLimit          = 200
	teamMessageDomainGeneral      = "general"
	teamDeliveryMaxPerInboxWindow = 50
)

// TeamConfig is the runtime policy for the war room. The zero value is
// disabled, which is what keeps the isolated (no-communication) baseline
// available for A/B comparison.
type TeamConfig struct {
	Enabled         bool
	BroadcastBudget int
	WarRoomLimit    int
	InboxInterval   time.Duration
	MaxPostRunes    int
	// IdleReportAfter enables the stalled broadcast. Zero disables it.
	IdleReportAfter time.Duration
}

// normalized fills defaults and clamps the configurable knobs.
func (c TeamConfig) normalized() TeamConfig {
	if c.BroadcastBudget <= 0 {
		c.BroadcastBudget = DefaultTeamBroadcastBudget
	}
	if c.BroadcastBudget > 20 {
		c.BroadcastBudget = 20
	}
	if c.WarRoomLimit <= 0 {
		c.WarRoomLimit = DefaultTeamWarRoomLimit
	}
	if c.WarRoomLimit > 50 {
		c.WarRoomLimit = 50
	}
	if c.InboxInterval <= 0 {
		c.InboxInterval = DefaultTeamInboxInterval
	}
	if c.InboxInterval < 20*time.Millisecond {
		c.InboxInterval = 20 * time.Millisecond
	}
	if c.InboxInterval > 30*time.Second {
		c.InboxInterval = 30 * time.Second
	}
	if c.MaxPostRunes <= 0 {
		c.MaxPostRunes = DefaultTeamPostMaxRunes
	}
	if c.MaxPostRunes < 40 {
		c.MaxPostRunes = 40
	}
	if c.MaxPostRunes > hardMaxTeamPostRunes {
		c.MaxPostRunes = hardMaxTeamPostRunes
	}
	if c.IdleReportAfter < 0 {
		c.IdleReportAfter = 0
	}
	if c.IdleReportAfter > 0 && c.IdleReportAfter < 100*time.Millisecond {
		c.IdleReportAfter = 100 * time.Millisecond
	}
	return c
}

// Message is one append-only team-ops record. It is deliberately not a
// Finding: a chat claim can only influence a decision after it is rewritten as
// an adjudicable finding with evidence.
type Message struct {
	Seq          int64    `json:"seq,omitempty"`
	ID           string   `json:"id"`
	RunID        string   `json:"runId"`
	TS           string   `json:"ts"`
	Actor        string   `json:"actor"`
	AssignmentID string   `json:"assignmentId,omitempty"`
	Kind         string   `json:"kind"`
	Visibility   string   `json:"visibility"`
	Recipient    string   `json:"recipient,omitempty"`
	Text         string   `json:"text"`
	EvidenceIDs  []string `json:"evidenceIds,omitempty"`
	// Verification and Unverified are derived on read. Unverified means the
	// message text is not adopted by a verified finding, so it stays a lead
	// even when its cited ids are real rows. EvidenceBacked separately records
	// that every cited id resolves to a real same-run EventEvidence event; it
	// is provenance, never a claim that the text is supported. The two fields
	// are deliberately not merged.
	Verification   string `json:"verification,omitempty"`
	Unverified     bool   `json:"unverified,omitempty"`
	EvidenceBacked bool   `json:"evidenceBacked,omitempty"`
	// Domain is the trust-routing domain, not a truth claim.
	Domain string `json:"domain,omitempty"`
	// IntelKind is the adjudicable meaning of the message. ExploitableOnPeer
	// marks attack intel that should also be tried against peer services.
	IntelKind         string `json:"intelKind,omitempty"`
	ExploitableOnPeer bool   `json:"exploitableOnPeer,omitempty"`
}

// TeamPost is the wire shape of one team_post tool call. It is written by the
// worker to a side-channel file and committed by the parent process.
type TeamPost struct {
	Kind              string   `json:"kind"`
	Text              string   `json:"text"`
	Evidence          []string `json:"evidence,omitempty"`
	Audience          string   `json:"audience,omitempty"`
	To                string   `json:"to,omitempty"`
	IntelKind         string   `json:"intelKind,omitempty"`
	ExploitableOnPeer bool     `json:"exploitableOnPeer,omitempty"`
	// Raw is the raw observation behind the intel (log line, payload, path).
	// Broadcast raw becomes public evidence; private raw is stored in a
	// recipient-only table and never enters the main timeline or planner.
	Raw string `json:"raw,omitempty"`
}

// InboxEntry is one line of a worker's parent-maintained inbox file.
type InboxEntry struct {
	ID                string   `json:"id,omitempty"`
	Seq               int64    `json:"seq,omitempty"`
	TS                string   `json:"ts,omitempty"`
	From              string   `json:"from,omitempty"`
	Kind              string   `json:"kind"`
	Text              string   `json:"text"`
	Evidence          []string `json:"evidence,omitempty"`
	Trust             float64  `json:"trust,omitempty"`
	Recipient         string   `json:"recipient,omitempty"`
	IntelKind         string   `json:"intelKind,omitempty"`
	ExploitableOnPeer bool     `json:"exploitableOnPeer,omitempty"`
	// EvidenceText is a short preview of the raw observation behind the intel,
	// so the receiving worker can reuse it without querying the timeline.
	EvidenceText string `json:"evidenceText,omitempty"`
	// Unverified and EvidenceBacked mirror the Message-derived fields. An
	// unverified message is a lead: the worker inbox renderer prefixes its text
	// with [unverified], and EvidenceBacked separately says the cited ids are
	// real evidence rows (provenance, not textual support). AWD service_hit or
	// credential messages use the same rule; they never require a flag.
	Unverified     bool `json:"unverified,omitempty"`
	EvidenceBacked bool `json:"evidenceBacked,omitempty"`
}

// MessageFilter narrows a message read. AfterSeq is exclusive.
type MessageFilter struct {
	AfterSeq   int64
	Visibility string
	Actor      string
	Kinds      []string
	Limit      int
}

// TrustTable is per-source, per-domain attention weight. It never changes what
// gets admitted or adjudicated; it only changes presentation order.
type TrustTable map[string]map[string]float64

// TrustWeight returns the routing weight for a source/domain pair.
func (t TrustTable) TrustWeight(source, domain string) float64 {
	if byDomain, ok := t[clean(source)]; ok {
		if weight, ok := byDomain[clean(domain)]; ok && weight > 0 {
			return weight
		}
	}
	return DefaultTrustWeight
}

// WarRoom is the compact planning view. It is derived from the append-only
// records and never replaces them.
type WarRoom struct {
	RunID      string       `json:"runId"`
	Active     []Assignment `json:"active,omitempty"`
	Broadcasts []Message    `json:"broadcasts,omitempty"`
	// AttackIntel is reusable intel for attackers: an attack vector observed
	// against this service image, exploitable on peer instances.
	AttackIntel []Message `json:"attackIntel,omitempty"`
	// DefenseIntel is intel a defender must self-check: observed attack
	// vectors and patch notices.
	DefenseIntel    []Message   `json:"defenseIntel,omitempty"`
	DeadEnds        []Finding   `json:"deadEnds,omitempty"`
	Unresolved      []string    `json:"unresolved,omitempty"`
	BroadcastsTotal int         `json:"broadcastsTotal"`
	PrivatesTotal   int         `json:"privatesTotal"`
	Metrics         TeamMetrics `json:"metrics"`
}

// TeamMetrics are the observation quantities of the team-ops layer.
type TeamMetrics struct {
	RunID                     string  `json:"runId"`
	Broadcasts                int     `json:"broadcasts"`
	Privates                  int     `json:"privates"`
	CrossBranchLatencySeconds float64 `json:"crossBranchLatencySeconds"`
	LatencySamples            int     `json:"latencySamples"`
	DuplicateExplorations     int     `json:"duplicateExplorations"`
}

// MessageDomain maps a message kind to its trust-routing domain.
func MessageDomain(kind string) string {
	switch clean(kind) {
	case TeamPostCredential:
		return "cred"
	case TeamPostBridge:
		return "network"
	case TeamPostDeadEnd:
		return "negative"
	case TeamPostFindingClaim:
		return "finding"
	case TeamPostAsk:
		return "coordination"
	case TeamPostServiceHit:
		return "defense"
	case TeamPostExploitFound, TeamPostOpponentPatched, TeamPostFlagFormat, TeamPostScore:
		return "attack"
	case TeamPostStalled:
		return "health"
	case TeamPostHint:
		return "coordination"
	default:
		return teamMessageDomainGeneral
	}
}

func validIntelKind(kind string) bool {
	switch clean(kind) {
	case IntelAttackVector, IntelPatch, IntelCredential, IntelDeadEnd, IntelFlag, IntelAsk:
		return true
	}
	return false
}

// ValidIntelKind reports whether a string is an adjudicable intel kind. The
// console API uses it to reject an unknown filter instead of silently returning
// an empty list.
func ValidIntelKind(kind string) bool {
	return validIntelKind(kind)
}

// ValidateTeamPost applies the scope and length rules that stop a worker from
// dumping a long report into the team channel. It is used both by the worker
// (fast local rejection) and by the parent (defence in depth).
func ValidateTeamPost(post TeamPost, maxRunes int) (TeamPost, error) {
	if maxRunes <= 0 {
		maxRunes = DefaultTeamPostMaxRunes
	}
	if maxRunes > hardMaxTeamPostRunes {
		maxRunes = hardMaxTeamPostRunes
	}
	post.Kind = strings.ToLower(clean(post.Kind))
	post.Audience = strings.ToLower(clean(post.Audience))
	post.To = clean(post.To)
	post.Text = strings.TrimSpace(post.Text)
	post.IntelKind = strings.ToLower(clean(post.IntelKind))
	post.Raw = strings.TrimSpace(post.Raw)
	switch post.Kind {
	case TeamPostCredential, TeamPostBridge, TeamPostDeadEnd, TeamPostFindingClaim, TeamPostAsk,
		TeamPostServiceHit, TeamPostExploitFound, TeamPostOpponentPatched, TeamPostFlagFormat,
		TeamPostScore, TeamPostStalled:
	default:
		return TeamPost{}, fmt.Errorf("%w: unknown message kind %q", ErrInvalid, post.Kind)
	}
	if post.IntelKind != "" && !validIntelKind(post.IntelKind) {
		return TeamPost{}, fmt.Errorf("%w: intelKind must be attack_vector|patch|credential|dead_end|flag|ask", ErrInvalid)
	}
	if post.Audience == "" {
		post.Audience = VisibilityBroadcast
	}
	switch post.Audience {
	case VisibilityBroadcast:
		post.To = ""
	case VisibilityPrivate:
		if post.To == "" {
			return TeamPost{}, fmt.Errorf("%w: a private message needs a recipient", ErrInvalid)
		}
	default:
		return TeamPost{}, fmt.Errorf("%w: audience must be broadcast|private", ErrInvalid)
	}
	if post.Text == "" {
		return TeamPost{}, fmt.Errorf("%w: text is empty", ErrInvalid)
	}
	if runes := []rune(post.Text); len(runes) > maxRunes {
		return TeamPost{}, fmt.Errorf("%w: text is %d runes, limit is %d (send a short signal, not a report)", ErrInvalid, len(runes), maxRunes)
	}
	if lines := strings.Count(post.Text, "\n") + 1; lines > maxTeamPostLines {
		return TeamPost{}, fmt.Errorf("%w: text has %d lines, limit is %d", ErrInvalid, lines, maxTeamPostLines)
	}
	post.Evidence = cleanIDs(post.Evidence)
	if post.Kind == TeamPostFindingClaim && len(post.Evidence) == 0 && post.Raw == "" {
		return TeamPost{}, fmt.Errorf("%w: a finding_claim must cite existing evidence ids or a raw observation; chat claims are not findings", ErrInvalid)
	}
	if post.IntelKind == IntelAttackVector && len(post.Evidence) == 0 && post.Raw == "" {
		return TeamPost{}, fmt.Errorf("%w: attack_vector intel must carry the raw observation (evidence ids or raw text) so it survives any later reinterpretation", ErrInvalid)
	}
	if runes := []rune(post.Raw); len(runes) > teamPostMaxRawRunes {
		return TeamPost{}, fmt.Errorf("%w: raw observation is %d runes, limit is %d", ErrInvalid, len(runes), teamPostMaxRawRunes)
	}
	return post, nil
}

func cleanIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		id = clean(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// PostMessage appends one message. There is no update or delete path: a later
// message may correct a claim, but the original observation stays.
func (s *Store) PostMessage(ctx context.Context, message Message) (Message, error) {
	message.RunID = clean(message.RunID)
	message.Actor = clean(message.Actor)
	message.AssignmentID = clean(message.AssignmentID)
	message.Kind = strings.ToLower(clean(message.Kind))
	message.Visibility = strings.ToLower(clean(message.Visibility))
	message.Recipient = clean(message.Recipient)
	message.Text = strings.TrimSpace(message.Text)
	message.Domain = clean(message.Domain)
	message.IntelKind = strings.ToLower(clean(message.IntelKind))
	if message.RunID == "" || message.Actor == "" || message.Kind == "" || message.Text == "" {
		return Message{}, ErrInvalid
	}
	switch message.Kind {
	case TeamPostCredential, TeamPostBridge, TeamPostDeadEnd, TeamPostFindingClaim, TeamPostAsk,
		TeamPostServiceHit, TeamPostExploitFound, TeamPostOpponentPatched, TeamPostFlagFormat,
		TeamPostScore, TeamPostStalled, TeamPostHint:
	default:
		return Message{}, ErrInvalid
	}
	if message.IntelKind != "" && !validIntelKind(message.IntelKind) {
		return Message{}, ErrInvalid
	}
	if message.Visibility == "" {
		message.Visibility = VisibilityBroadcast
	}
	if message.Visibility != VisibilityBroadcast && message.Visibility != VisibilityPrivate {
		return Message{}, ErrInvalid
	}
	if message.Visibility == VisibilityPrivate && message.Recipient == "" {
		return Message{}, ErrInvalid
	}
	if runes := []rune(message.Text); len(runes) > hardMaxTeamPostRunes {
		return Message{}, fmt.Errorf("%w: message exceeds %d runes", ErrInvalid, hardMaxTeamPostRunes)
	}
	if message.Domain == "" {
		message.Domain = MessageDomain(message.Kind)
	}
	if message.ID == "" {
		message.ID = store.NewID("msg")
	}
	if message.TS == "" {
		message.TS = now()
	}
	message.EvidenceIDs = cleanIDs(message.EvidenceIDs)
	exploitable := 0
	if message.ExploitableOnPeer {
		exploitable = 1
	}
	_, err := s.st.DB.ExecContext(ctx, `INSERT INTO timeline_messages
		(id, run_id, ts, actor, assignment_id, kind, visibility, recipient, text, evidence_ids, domain,
		 intel_kind, exploitable_on_peer)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		message.ID, message.RunID, message.TS, message.Actor, message.AssignmentID,
		message.Kind, message.Visibility, message.Recipient, message.Text,
		idsJSON(message.EvidenceIDs), message.Domain, message.IntelKind, exploitable)
	if err != nil {
		return Message{}, err
	}
	if s.OnMessage != nil {
		s.OnMessage(message)
	}
	return message, nil
}

// PrivateEvidence is the raw observation behind a private team message. It is
// stored outside timeline_events on purpose: the planner and every worker that
// is not the recipient must not be able to read it through the timeline tool,
// the event list, or the war room.
type PrivateEvidence struct {
	ID           string `json:"id"`
	RunID        string `json:"runId"`
	TS           string `json:"ts"`
	Actor        string `json:"actor"`
	AssignmentID string `json:"assignmentId,omitempty"`
	Recipient    string `json:"recipient"`
	Summary      string `json:"summary,omitempty"`
	Body         string `json:"body"`
}

// AppendPrivateEvidence stores one recipient-scoped raw observation.
func (s *Store) AppendPrivateEvidence(ctx context.Context, evidence PrivateEvidence) (PrivateEvidence, error) {
	evidence.RunID = clean(evidence.RunID)
	evidence.Actor = clean(evidence.Actor)
	evidence.AssignmentID = clean(evidence.AssignmentID)
	evidence.Recipient = clean(evidence.Recipient)
	evidence.Summary = strings.TrimSpace(evidence.Summary)
	evidence.Body = strings.TrimSpace(evidence.Body)
	if evidence.RunID == "" || evidence.Recipient == "" || evidence.Body == "" {
		return PrivateEvidence{}, ErrInvalid
	}
	if evidence.ID == "" {
		evidence.ID = store.NewID("pev")
	}
	if evidence.TS == "" {
		evidence.TS = now()
	}
	_, err := s.st.DB.ExecContext(ctx, `INSERT INTO timeline_private_evidence
		(id, run_id, ts, actor, assignment_id, recipient, summary, body)
		VALUES (?,?,?,?,?,?,?,?)`,
		evidence.ID, evidence.RunID, evidence.TS, evidence.Actor, evidence.AssignmentID,
		evidence.Recipient, evidence.Summary, evidence.Body)
	if err != nil {
		return PrivateEvidence{}, err
	}
	return evidence, nil
}

// PrivateEvidenceForRecipient loads private evidence only when the caller is
// the recipient. An empty recipient matches nothing.
func (s *Store) PrivateEvidenceForRecipient(ctx context.Context, runID, recipient string, ids []string) (map[string]PrivateEvidence, error) {
	recipient = clean(recipient)
	if recipient == "" || len(ids) == 0 {
		return map[string]PrivateEvidence{}, nil
	}
	return s.privateEvidenceWhere(ctx, clean(runID), " AND recipient=?", []any{recipient}, ids)
}

// PrivateEvidenceForWorker loads the private raw observations addressed to one
// worker. A worker is addressable by both its worker id and its assignment id,
// so both are checked; any other worker (and the planner) gets nothing. It is
// the store-side gate for the recipient-only read_private_evidence tool.
func (s *Store) PrivateEvidenceForWorker(ctx context.Context, runID, workerID, assignmentID string, ids []string) ([]PrivateEvidence, error) {
	runID = clean(runID)
	if runID == "" || len(ids) == 0 {
		return []PrivateEvidence{}, nil
	}
	recipients := make([]string, 0, 2)
	for _, recipient := range []string{clean(workerID), clean(assignmentID)} {
		if recipient == "" {
			continue
		}
		duplicate := false
		for _, existing := range recipients {
			if existing == recipient {
				duplicate = true
				break
			}
		}
		if !duplicate {
			recipients = append(recipients, recipient)
		}
	}
	if len(recipients) == 0 {
		return []PrivateEvidence{}, nil
	}
	placeholders := make([]string, 0, len(recipients))
	args := []any{runID}
	for _, recipient := range recipients {
		placeholders = append(placeholders, "?")
		args = append(args, recipient)
	}
	idPlaceholders := make([]string, 0, len(ids))
	for _, id := range ids {
		id = clean(id)
		if id == "" {
			continue
		}
		idPlaceholders = append(idPlaceholders, "?")
		args = append(args, id)
	}
	if len(idPlaceholders) == 0 {
		return []PrivateEvidence{}, nil
	}
	rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, ts, actor, assignment_id,
		recipient, summary, body FROM timeline_private_evidence
		WHERE run_id=? AND recipient IN (`+strings.Join(placeholders, ",")+`)
		  AND id IN (`+strings.Join(idPlaceholders, ",")+`) ORDER BY seq ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PrivateEvidence, 0, len(ids))
	for rows.Next() {
		var evidence PrivateEvidence
		if err := rows.Scan(&evidence.ID, &evidence.RunID, &evidence.TS, &evidence.Actor,
			&evidence.AssignmentID, &evidence.Recipient, &evidence.Summary, &evidence.Body); err != nil {
			return nil, err
		}
		out = append(out, evidence)
	}
	return out, rows.Err()
}

// PrivateEvidenceForConsole is the human-console view: it has no recipient
// filter, but it is only reachable from the authenticated console API.
func (s *Store) PrivateEvidenceForConsole(ctx context.Context, runID string, ids []string) (map[string]PrivateEvidence, error) {
	return s.privateEvidenceWhere(ctx, clean(runID), "", nil, ids)
}

// AllPrivateEvidence returns every private raw observation on a run, in
// append order, with no recipient filter. It exists for the human/forensic
// full export only; the planner and worker read paths never call it.
func (s *Store) AllPrivateEvidence(ctx context.Context, runID string) ([]PrivateEvidence, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, ErrInvalid
	}
	rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, ts, actor, assignment_id,
		recipient, summary, body FROM timeline_private_evidence
		WHERE run_id=? ORDER BY seq ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PrivateEvidence{}
	for rows.Next() {
		var evidence PrivateEvidence
		if err := rows.Scan(&evidence.ID, &evidence.RunID, &evidence.TS, &evidence.Actor,
			&evidence.AssignmentID, &evidence.Recipient, &evidence.Summary, &evidence.Body); err != nil {
			return nil, err
		}
		out = append(out, evidence)
	}
	return out, rows.Err()
}

func (s *Store) privateEvidenceWhere(ctx context.Context, runID, extra string, args []any, ids []string) (map[string]PrivateEvidence, error) {
	out := map[string]PrivateEvidence{}
	if runID == "" || len(ids) == 0 {
		return out, nil
	}
	placeholders := make([]string, 0, len(ids))
	queryArgs := []any{runID}
	queryArgs = append(queryArgs, args...)
	for _, id := range ids {
		id = clean(id)
		if id == "" {
			continue
		}
		placeholders = append(placeholders, "?")
		queryArgs = append(queryArgs, id)
	}
	if len(placeholders) == 0 {
		return out, nil
	}
	rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, ts, actor, assignment_id,
		recipient, summary, body FROM timeline_private_evidence
		WHERE run_id=?`+extra+` AND id IN (`+strings.Join(placeholders, ",")+`)`, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var evidence PrivateEvidence
		if err := rows.Scan(&evidence.ID, &evidence.RunID, &evidence.TS, &evidence.Actor,
			&evidence.AssignmentID, &evidence.Recipient, &evidence.Summary, &evidence.Body); err != nil {
			return nil, err
		}
		out[evidence.ID] = evidence
	}
	return out, rows.Err()
}

// Messages reads messages in chronological order. With a positive Limit the
// newest N are returned, still in chronological order.
func (s *Store) Messages(ctx context.Context, runID string, filter MessageFilter) ([]Message, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, ErrInvalid
	}
	query := `SELECT seq, id, run_id, ts, actor, assignment_id, kind, visibility, recipient, text,
		evidence_ids, domain, intel_kind, exploitable_on_peer FROM timeline_messages WHERE run_id=?`
	args := []any{runID}
	if filter.AfterSeq > 0 {
		query += " AND seq > ?"
		args = append(args, filter.AfterSeq)
	}
	if filter.Visibility != "" {
		query += " AND visibility=?"
		args = append(args, clean(filter.Visibility))
	}
	if filter.Actor != "" {
		query += " AND actor=?"
		args = append(args, clean(filter.Actor))
	}
	if len(filter.Kinds) > 0 {
		placeholders := make([]string, 0, len(filter.Kinds))
		for _, kind := range filter.Kinds {
			placeholders = append(placeholders, "?")
			args = append(args, clean(kind))
		}
		query += " AND kind IN (" + strings.Join(placeholders, ",") + ")"
	}
	if filter.Limit > 0 {
		query += " ORDER BY seq DESC LIMIT ?"
		args = append(args, filter.Limit)
	} else {
		query += " ORDER BY seq ASC"
	}
	rows, err := s.st.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var message Message
		var evidence string
		var exploitable int
		if err := rows.Scan(&message.Seq, &message.ID, &message.RunID, &message.TS,
			&message.Actor, &message.AssignmentID, &message.Kind, &message.Visibility,
			&message.Recipient, &message.Text, &evidence, &message.Domain,
			&message.IntelKind, &exploitable); err != nil {
			return nil, err
		}
		message.EvidenceIDs = parseIDs(evidence)
		message.ExploitableOnPeer = exploitable != 0
		out = append(out, message)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if filter.Limit > 0 {
		for left, right := 0, len(out)-1; left < right; left, right = left+1, right-1 {
			out[left], out[right] = out[right], out[left]
		}
	}
	if err := s.stampMessagesVerification(ctx, runID, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Console defaults for the read-only team message feed. The returned list is
// bounded; the exact total is reported separately so the UI can say it was
// truncated instead of silently showing a short page.
const (
	DefaultTeamMessagesLimit = 20
	MaxTeamMessagesLimit     = 50
)

// TeamMessageQuery narrows the console feed. Scope is all|broadcast|private;
// IntelKinds filters on intel_kind (attack_vector/...), not the message kind.
type TeamMessageQuery struct {
	Scope      string
	IntelKinds []string
	Limit      int
}

// TeamMessageView is one message as the human console sees it. It is a read
// projection: source is the posting worker, scope is the visibility audience,
// and objectiveKind is joined from the message's assignment. A private message
// is visible here for human review but still absent from the planner war room.
type TeamMessageView struct {
	ID                string   `json:"id"`
	Source            string   `json:"source"`
	AssignmentID      string   `json:"assignmentId,omitempty"`
	Scope             string   `json:"scope"`
	Kind              string   `json:"kind"`
	IntelKind         string   `json:"intelKind,omitempty"`
	ObjectiveKind     string   `json:"objectiveKind,omitempty"`
	Text              string   `json:"text"`
	Recipient         string   `json:"recipient,omitempty"`
	EvidenceIDs       []string `json:"evidenceIds,omitempty"`
	CreatedAt         string   `json:"createdAt"`
	ExploitableOnPeer bool     `json:"exploitableOnPeer"`
}

// TeamMessages returns the newest team messages first plus the exact number of
// messages matching the same filters. It never reads or writes the main
// timeline.
func (s *Store) TeamMessages(ctx context.Context, runID string, query TeamMessageQuery) ([]TeamMessageView, int, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, 0, ErrInvalid
	}
	where := []string{"m.run_id = ?"}
	args := []any{runID}
	switch scope := clean(query.Scope); scope {
	case "", "all":
		// no visibility filter
	case VisibilityBroadcast, VisibilityPrivate:
		where = append(where, "m.visibility = ?")
		args = append(args, scope)
	default:
		return nil, 0, fmt.Errorf("%w: scope must be all, broadcast or private", ErrInvalid)
	}
	if len(query.IntelKinds) > 0 {
		placeholders := make([]string, 0, len(query.IntelKinds))
		for _, kind := range query.IntelKinds {
			kind = clean(kind)
			if !validIntelKind(kind) {
				return nil, 0, fmt.Errorf("%w: unknown intel kind %q", ErrInvalid, kind)
			}
			placeholders = append(placeholders, "?")
			args = append(args, kind)
		}
		where = append(where, "m.intel_kind IN ("+strings.Join(placeholders, ",")+")")
	}
	limit := query.Limit
	if limit <= 0 {
		limit = DefaultTeamMessagesLimit
	}
	if limit > MaxTeamMessagesLimit {
		limit = MaxTeamMessagesLimit
	}
	clause := strings.Join(where, " AND ")
	var total int
	if err := s.st.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM timeline_messages m WHERE `+clause, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	listArgs := append(append([]any{}, args...), limit)
	rows, err := s.st.DB.QueryContext(ctx, `SELECT m.id, m.ts, m.actor, m.assignment_id, m.kind,
		m.visibility, m.intel_kind, m.exploitable_on_peer, m.text, m.recipient, m.evidence_ids,
		COALESCE(a.objective_kind, '')
		FROM timeline_messages m
		LEFT JOIN timeline_assignments a ON a.id = m.assignment_id AND a.run_id = m.run_id
		WHERE `+clause+` ORDER BY m.seq DESC LIMIT ?`, listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []TeamMessageView{}
	for rows.Next() {
		var view TeamMessageView
		var evidence string
		var exploitable int
		if err := rows.Scan(&view.ID, &view.CreatedAt, &view.Source, &view.AssignmentID,
			&view.Kind, &view.Scope, &view.IntelKind, &exploitable, &view.Text,
			&view.Recipient, &evidence, &view.ObjectiveKind); err != nil {
			return nil, 0, err
		}
		view.EvidenceIDs = parseIDs(evidence)
		view.ExploitableOnPeer = exploitable != 0
		out = append(out, view)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// MaxMessageSeq returns the current inbox cursor for a run.
func (s *Store) MaxMessageSeq(ctx context.Context, runID string) (int64, error) {
	runID = clean(runID)
	if runID == "" {
		return 0, ErrInvalid
	}
	var seq int64
	if err := s.st.DB.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq),0) FROM timeline_messages WHERE run_id=?`, runID).Scan(&seq); err != nil {
		return 0, err
	}
	return seq, nil
}

// TrustTable reads every routing weight of a run.
func (s *Store) TrustTable(ctx context.Context, runID string) (TrustTable, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, ErrInvalid
	}
	rows, err := s.st.DB.QueryContext(ctx,
		`SELECT source, domain, weight FROM timeline_team_trust WHERE run_id=?`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	table := TrustTable{}
	for rows.Next() {
		var source, domain string
		var weight float64
		if err := rows.Scan(&source, &domain, &weight); err != nil {
			return nil, err
		}
		if table[source] == nil {
			table[source] = map[string]float64{}
		}
		table[source][domain] = weight
	}
	return table, rows.Err()
}

// BumpTrust updates one (source, domain) routing weight. A failure lowers the
// weight slightly more than a success raises it, so noisy peers lose attention
// first, but the clamp keeps them routable: one mistake is not a verdict.
func (s *Store) BumpTrust(ctx context.Context, runID, source, domain string, delta float64) error {
	runID = clean(runID)
	source = clean(source)
	domain = clean(domain)
	if runID == "" || source == "" {
		return ErrInvalid
	}
	if domain == "" {
		domain = teamMessageDomainGeneral
	}
	return s.st.WithTx(func(tx *sql.Tx) error {
		var current float64
		err := tx.QueryRowContext(ctx, `SELECT weight FROM timeline_team_trust
			WHERE run_id=? AND source=? AND domain=?`, runID, source, domain).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			current = DefaultTrustWeight
		} else if err != nil {
			return err
		}
		next := current + delta
		if next < MinTrustWeight {
			next = MinTrustWeight
		}
		if next > MaxTrustWeight {
			next = MaxTrustWeight
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO timeline_team_trust
			(run_id, source, domain, weight, updated_at) VALUES (?,?,?,?,?)
			ON CONFLICT(run_id, source, domain) DO UPDATE SET
				weight=excluded.weight, updated_at=excluded.updated_at`,
			runID, source, domain, next, now())
		return err
	})
}

// RecordDelivery remembers that a worker saw a message. It is append-only and
// de-duplicated per (assignment, message); it feeds the latency metric only.
func (s *Store) RecordDelivery(ctx context.Context, runID, assignmentID, messageID string) error {
	runID = clean(runID)
	assignmentID = clean(assignmentID)
	messageID = clean(messageID)
	if runID == "" || assignmentID == "" || messageID == "" {
		return ErrInvalid
	}
	_, err := s.st.DB.ExecContext(ctx, `INSERT OR IGNORE INTO timeline_team_deliveries
		(run_id, assignment_id, message_id, delivered_at) VALUES (?,?,?,?)`,
		runID, assignmentID, messageID, now())
	return err
}

// messageScore is the attention score: source trust (routing) plus kind
// priority (decision value). It is a presentation heuristic only.
func messageScore(message Message, trust TrustTable) float64 {
	priority := 0.5
	// Time-sensitive reusable attack intel outranks everything: the opponent
	// may patch within minutes, so this must win the next broadcast slot.
	if message.IntelKind == IntelAttackVector && message.ExploitableOnPeer {
		priority = 2.0
	} else {
		switch message.Kind {
		case TeamPostCredential:
			priority = 1.0
		case TeamPostExploitFound, TeamPostServiceHit, TeamPostOpponentPatched:
			priority = 0.95
		case TeamPostBridge:
			priority = 0.9
		case TeamPostDeadEnd:
			priority = 0.8
		case TeamPostAsk:
			priority = 0.7
		case TeamPostFindingClaim:
			priority = 0.6
		}
		if message.IntelKind == IntelAttackVector {
			priority += 0.2
		}
	}
	return 0.65*trust.TrustWeight(message.Actor, message.Domain) + 0.35*priority
}

// RankMessages orders messages by attention score, newest first on ties. It
// returns a copy and never drops a message.
func RankMessages(messages []Message, trust TrustTable) []Message {
	out := append([]Message(nil), messages...)
	sort.SliceStable(out, func(i, j int) bool {
		left, right := messageScore(out[i], trust), messageScore(out[j], trust)
		if left == right {
			return out[i].Seq > out[j].Seq
		}
		return left > right
	})
	return out
}

// SelectBroadcasts applies the broadcast budget to a pending queue. The rest
// stay pending for the next window, so budgeting paces attention instead of
// deleting observations.
func SelectBroadcasts(pending []Message, budget int, trust TrustTable) (selected, rest []Message) {
	if budget <= 0 {
		budget = DefaultTeamBroadcastBudget
	}
	ranked := RankMessages(pending, trust)
	if len(ranked) <= budget {
		return ranked, nil
	}
	return ranked[:budget], ranked[budget:]
}

// BuildWarRoom derives the compact planner view: active assignments, the top-k
// broadcasts, dead ends and unresolved dependencies. The planner never needs
// the raw event log for coordination.
func BuildWarRoom(ctx context.Context, st *Store, runID string, cfg TeamConfig) (WarRoom, error) {
	if st == nil {
		return WarRoom{}, fmt.Errorf("timeline: nil store")
	}
	cfg = cfg.normalized()
	runID = clean(runID)
	if runID == "" {
		return WarRoom{}, ErrInvalid
	}
	assignments, err := st.Assignments(ctx, runID, "")
	if err != nil {
		return WarRoom{}, err
	}
	findings, err := st.Findings(ctx, runID, 0)
	if err != nil {
		return WarRoom{}, err
	}
	messages, err := st.Messages(ctx, runID, MessageFilter{Limit: teamWarRoomScanLimit})
	if err != nil {
		return WarRoom{}, err
	}
	trust, err := st.TrustTable(ctx, runID)
	if err != nil {
		return WarRoom{}, err
	}
	metrics, err := st.TeamMetrics(ctx, runID)
	if err != nil {
		return WarRoom{}, err
	}
	room := WarRoom{RunID: runID, Metrics: metrics}
	room.BroadcastsTotal = metrics.Broadcasts
	room.PrivatesTotal = metrics.Privates

	findingIDs := map[string]bool{}
	for _, finding := range findings {
		findingIDs[finding.ID] = true
	}
	for _, assignment := range assignments {
		switch assignment.Status {
		case AssignmentPending, AssignmentRunning:
			room.Active = append(room.Active, assignment)
			for _, id := range assignment.FromFindings {
				if !findingIDs[id] {
					room.Unresolved = append(room.Unresolved,
						fmt.Sprintf("assignment %s depends on missing fact %s", assignment.ID, id))
				}
			}
		}
	}
	for _, finding := range findings {
		if finding.Kind == FindingNegative || finding.FactKind == FindingNegative {
			room.DeadEnds = append(room.DeadEnds, finding)
		}
	}
	if len(room.DeadEnds) > 10 {
		room.DeadEnds = room.DeadEnds[len(room.DeadEnds)-10:]
	}

	var broadcasts []Message
	var attackIntel, defenseIntel []Message
	for _, message := range messages {
		if message.Visibility != VisibilityBroadcast {
			continue
		}
		broadcasts = append(broadcasts, message)
		switch {
		case message.IntelKind == IntelAttackVector:
			// The same broadcast is visible to both sides; these are two views.
			if message.ExploitableOnPeer {
				attackIntel = append(attackIntel, message)
			}
			defenseIntel = append(defenseIntel, message)
		case message.IntelKind == IntelPatch:
			defenseIntel = append(defenseIntel, message)
		}
	}
	ranked := RankMessages(broadcasts, trust)
	if len(ranked) > cfg.WarRoomLimit {
		ranked = ranked[:cfg.WarRoomLimit]
	}
	room.Broadcasts = ranked
	room.AttackIntel = capMessages(RankMessages(attackIntel, trust), cfg.WarRoomLimit)
	room.DefenseIntel = capMessages(RankMessages(defenseIntel, trust), cfg.WarRoomLimit)
	room.Unresolved = append(room.Unresolved, unansweredAsks(messages)...)
	return room, nil
}

// capMessages keeps the top n ranked messages.
func capMessages(messages []Message, n int) []Message {
	if n > 0 && len(messages) > n {
		return messages[:n]
	}
	return messages
}

// unansweredAsks reports broadcast asks that no different actor answered after
// them. It is a coarse but auditable definition of an unresolved dependency.
func unansweredAsks(messages []Message) []string {
	var out []string
	for _, ask := range messages {
		if ask.Kind != TeamPostAsk || ask.Visibility != VisibilityBroadcast {
			continue
		}
		answered := false
		for _, later := range messages {
			if later.Seq <= ask.Seq || later.Actor == ask.Actor {
				continue
			}
			answered = true
			break
		}
		if !answered {
			out = append(out, fmt.Sprintf("unanswered ask from %s: %s", ask.Actor, ask.Text))
		}
	}
	if len(out) > 5 {
		out = out[len(out)-5:]
	}
	return out
}

// TeamMetrics computes the observation quantities from the append-only rows.
func (s *Store) TeamMetrics(ctx context.Context, runID string) (TeamMetrics, error) {
	runID = clean(runID)
	metrics := TeamMetrics{RunID: runID}
	if runID == "" {
		return metrics, ErrInvalid
	}
	if err := s.st.DB.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN visibility=? THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN visibility=? THEN 1 ELSE 0 END),0)
		FROM timeline_messages WHERE run_id=?`,
		VisibilityBroadcast, VisibilityPrivate, runID).
		Scan(&metrics.Broadcasts, &metrics.Privates); err != nil {
		return metrics, err
	}
	assignments, err := s.Assignments(ctx, runID, "")
	if err != nil {
		return metrics, err
	}
	metrics.DuplicateExplorations = countDuplicateExplorations(assignments)
	latency, samples, err := s.crossBranchLatency(ctx, runID, assignments)
	if err != nil {
		return metrics, err
	}
	metrics.CrossBranchLatencySeconds = latency
	metrics.LatencySamples = samples
	return metrics, nil
}

// countDuplicateExplorations counts attempts beyond the first for the same
// target+objective. It is intentionally coarse: two genuinely different
// methods with the same objective look like a duplicate here.
func countDuplicateExplorations(assignments []Assignment) int {
	groups := map[string]int{}
	for _, assignment := range assignments {
		groups[clean(assignment.Target)+"\x00"+clean(assignment.Objective)]++
	}
	duplicates := 0
	for _, count := range groups {
		if count > 1 {
			duplicates += count - 1
		}
	}
	return duplicates
}

// crossBranchLatency measures, for every assignment after the first, the time
// from its claim to its first delivered broadcast. That is the number the team
// layer is supposed to shrink.
func (s *Store) crossBranchLatency(ctx context.Context, runID string, assignments []Assignment) (float64, int, error) {
	if len(assignments) < 2 {
		return 0, 0, nil
	}
	rows, err := s.st.DB.QueryContext(ctx, `SELECT a.id, a.claimed_at, MIN(d.delivered_at)
		FROM timeline_team_deliveries d
		JOIN timeline_assignments a ON a.id = d.assignment_id
		JOIN timeline_messages m ON m.id = d.message_id AND m.visibility=?
		WHERE d.run_id=?
		GROUP BY a.id, a.claimed_at`, VisibilityBroadcast, runID)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	first := assignments[0].ID
	total := 0.0
	samples := 0
	for rows.Next() {
		var assignmentID, claimedAt, deliveredAt string
		if err := rows.Scan(&assignmentID, &claimedAt, &deliveredAt); err != nil {
			return 0, 0, err
		}
		if assignmentID == first {
			continue
		}
		claimed, claimErr := time.Parse(time.RFC3339Nano, claimedAt)
		delivered, deliverErr := time.Parse(time.RFC3339Nano, deliveredAt)
		if claimErr != nil || deliverErr != nil {
			continue
		}
		elapsed := delivered.Sub(claimed).Seconds()
		if elapsed < 0 {
			continue
		}
		total += elapsed
		samples++
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if samples == 0 {
		return 0, 0, nil
	}
	return total / float64(samples), samples, nil
}

// Text renders the planner-facing war room. It stays compact: bounded titles,
// top-k broadcasts and only unresolved questions.
func (w WarRoom) Text() string {
	var b strings.Builder
	b.WriteString("## War room (team coordination, compact)\n")
	fmt.Fprintf(&b, "Broadcasts: %d total; private messages: %d.\n", w.BroadcastsTotal, w.PrivatesTotal)
	b.WriteString("\n### Active assignments by objective kind\n")
	if len(w.Active) == 0 {
		b.WriteString("(none)\n")
	}
	groups := []struct {
		title string
		kinds map[string]bool
	}{
		{"Attack", map[string]bool{ObjectiveKindAttack: true}},
		{"Defend", map[string]bool{ObjectiveKindDefend: true}},
		{"Recon / other", nil},
	}
	written := 0
	for _, group := range groups {
		lines := 0
		for _, assignment := range w.Active {
			kind := NormalizeObjectiveKind(assignment.ObjectiveKind)
			if group.kinds != nil && !group.kinds[kind] {
				continue
			}
			if group.kinds == nil && (kind == ObjectiveKindAttack || kind == ObjectiveKindDefend) {
				continue
			}
			if lines == 0 {
				fmt.Fprintf(&b, "%s:\n", group.title)
			}
			lines++
			written++
			fmt.Fprintf(&b, "- [%s] %s: %s (%s, kind %s, worker %s, from %s)\n",
				assignment.ID, clipText(assignment.Target, 60), clipText(assignment.Objective, 160),
				assignment.Status, kind, firstNonEmpty(assignment.Worker, "-"),
				firstNonEmpty(strings.Join(assignment.FromFindings, ","), "-"))
		}
	}
	if written == 0 {
		b.WriteString("(no grouped assignments)\n")
	}
	b.WriteString("\n### Reusable attack intel (for attacking peer services)\n")
	if len(w.AttackIntel) == 0 {
		b.WriteString("(none; broadcast attack_vector with exploitableOnPeer=true)\n")
	}
	for _, message := range w.AttackIntel {
		fmt.Fprintf(&b, "- [%s/%s] %s%s%s\n", message.Actor, firstNonEmpty(message.IntelKind, message.Kind),
			messagePlannerLabel(message), clipText(message.Text, DefaultTeamPostMaxRunes), evidenceSuffix(message.EvidenceIDs))
	}
	b.WriteString("\n### Vulnerability intel to self-check (for defenders)\n")
	if len(w.DefenseIntel) == 0 {
		b.WriteString("(none)\n")
	}
	for _, message := range w.DefenseIntel {
		fmt.Fprintf(&b, "- [%s/%s] %s%s%s\n", message.Actor, firstNonEmpty(message.IntelKind, message.Kind),
			messagePlannerLabel(message), clipText(message.Text, DefaultTeamPostMaxRunes), evidenceSuffix(message.EvidenceIDs))
	}
	b.WriteString("\n### Recent broadcasts (top-k by trust/decision value)\n")
	if len(w.Broadcasts) == 0 {
		b.WriteString("(none)\n")
	}
	for _, message := range w.Broadcasts {
		fmt.Fprintf(&b, "- [%s/%s] %s%s%s\n", message.Actor, message.Kind,
			messagePlannerLabel(message), clipText(message.Text, DefaultTeamPostMaxRunes), evidenceSuffix(message.EvidenceIDs))
	}
	b.WriteString("\n### Dead ends\n")
	if len(w.DeadEnds) == 0 {
		b.WriteString("(none)\n")
	}
	for _, finding := range w.DeadEnds {
		fmt.Fprintf(&b, "- [%s] %s%s: %s\n", finding.ID, findingPlannerLabel(finding),
			clipText(finding.Title, 80), clipText(findingSummary(finding), 160))
	}
	b.WriteString("\n### Unresolved dependencies\n")
	if len(w.Unresolved) == 0 {
		b.WriteString("(none)\n")
	}
	for _, line := range w.Unresolved {
		fmt.Fprintf(&b, "- %s\n", line)
	}
	b.WriteString("\n### Ops\n")
	fmt.Fprintf(&b, "cross-branch latency: %.1fs over %d assignment(s); duplicate explorations: %d.\n",
		w.Metrics.CrossBranchLatencySeconds, w.Metrics.LatencySamples, w.Metrics.DuplicateExplorations)
	return strings.TrimSpace(b.String())
}

// WorkerText is the compact pre-claim view a worker gets: who else is running
// and what the channel recently said. It does not include private messages.
func (w WarRoom) WorkerText() string {
	var b strings.Builder
	b.WriteString("## Teammates (same run)\n")
	count := 0
	for _, assignment := range w.Active {
		count++
		fmt.Fprintf(&b, "- [%s] kind %s, worker %s: %s (%s)\n",
			assignment.ID, NormalizeObjectiveKind(assignment.ObjectiveKind),
			firstNonEmpty(assignment.Worker, "-"),
			clipText(assignment.Objective, 160), assignment.Status)
	}
	if count == 0 {
		b.WriteString("(none)\n")
	}
	if len(w.AttackIntel) > 0 {
		b.WriteString("\n## Reusable attack intel (try it against peer services)\n")
		for _, message := range w.AttackIntel {
			fmt.Fprintf(&b, "- [%s] %s%s%s\n", message.Actor, messagePlannerLabel(message),
				clipText(message.Text, DefaultTeamPostMaxRunes), evidenceSuffix(message.EvidenceIDs))
		}
	}
	if len(w.DefenseIntel) > 0 {
		b.WriteString("\n## Vulnerability intel to self-check (defenders)\n")
		for _, message := range w.DefenseIntel {
			fmt.Fprintf(&b, "- [%s] %s%s%s\n", message.Actor, messagePlannerLabel(message),
				clipText(message.Text, DefaultTeamPostMaxRunes), evidenceSuffix(message.EvidenceIDs))
		}
	}
	b.WriteString("\n## Recent team broadcasts\n")
	if len(w.Broadcasts) == 0 {
		b.WriteString("(none yet; publish what you learn with team_post)\n")
	}
	for _, message := range w.Broadcasts {
		fmt.Fprintf(&b, "- [%s/%s] %s%s%s\n", message.Actor, message.Kind,
			messagePlannerLabel(message), clipText(message.Text, DefaultTeamPostMaxRunes), evidenceSuffix(message.EvidenceIDs))
	}
	return strings.TrimSpace(b.String())
}

// messagePlannerLabel marks a coordination message that is not adopted by a
// verified finding as unverified. The read path stamps Unverified from the same
// validation used for findings; the empty-evidence check is the conservative
// fallback.
func messagePlannerLabel(message Message) string {
	if message.Unverified || len(message.EvidenceIDs) == 0 {
		return findingUnverifiedLabel
	}
	return ""
}

func evidenceSuffix(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return " (evidence: " + strings.Join(ids, ",") + ")"
}
