// Package timeline implements an append-only event timeline for a single run.
// Findings are structured, freely written intermediate records on the timeline;
// they replace the mutable blackboard used by older agent architectures.
package timeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/guaidao2/nullbyte/internal/store"
)

// Event kinds. A finding is both a structured record and a timeline event.
const (
	EventMessage             = "message"
	EventTool                = "tool"
	EventEvidence            = "evidence"
	EventFinding             = "finding"
	EventAsset               = "asset"
	EventGoal                = "goal"
	EventRunStarted          = "run_started"
	EventAssignment          = "assignment"
	EventAssignmentDone      = "assignment_done"
	EventAssignmentFailed    = "assignment_failed"
	EventGoalAchieved        = "goal_achieved"
	EventGoalReopened        = "goal_reopened"
	EventRunCanceled         = "run_canceled"
	EventBootstrapSeeded     = "bootstrap_seeded"
	EventBootstrapDone       = "bootstrap_completed"
	EventBootstrapFailed     = "bootstrap_failed"
	EventPlannerNoop         = "planner_noop"
	EventPlannerFailed       = "planner_failed"
	EventAssignmentConcluded = "assignment_concluded"
	EventAssignmentReleased  = "assignment_released"
	EventAssignmentCanceled  = "assignment_canceled"
	EventBatchFailed         = "batch_failed"
	EventRunStalled          = "run_stalled"
	// EventArchiveError records a forensic archive write failure. It never
	// stops the timeline itself, but the run is paused and the full export's
	// archiveVerified becomes false.
	EventArchiveError = "archive_error"
	// EventGoalCandidate is a decision-only hint that a worker observed
	// something that looks like the goal result (typically a flag). It never
	// achieves the goal: the planner still decides.
	EventGoalCandidate = "goal_candidate"
)

// Finding kinds. A finding is an intermediate product, not necessarily a
// confirmed result.
const (
	FindingResult     = "result"
	FindingAsset      = "asset"
	FindingLead       = "lead"
	FindingNegative   = "negative"
	FindingCorrection = "correction"
	// FindingHint is human guidance. Only the human hint endpoint writes it;
	// planner/worker model output may not mint hints.
	FindingHint = "hint"
)

// Finding status values.
const (
	StatusOpen      = "open"
	StatusConfirmed = "confirmed"
	StatusRejected  = "rejected"
)

// Goal status values.
const (
	GoalOpen     = "open"
	GoalAchieved = "achieved"
)

var (
	ErrNotFound = errors.New("timeline: not found")
	ErrConflict = errors.New("timeline: conflict")
	ErrInvalid  = errors.New("timeline: invalid input")
)

// Event is one entry in the run's chronology. Body is free text; EvidenceIDs
// point at other evidence events on the same timeline.
type Event struct {
	ID          string   `json:"id"`
	RunID       string   `json:"runId"`
	TS          string   `json:"ts"`
	Seq         int64    `json:"seq,omitempty"`
	Actor       string   `json:"actor"`
	Kind        string   `json:"kind"`
	Target      string   `json:"target,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Body        string   `json:"body,omitempty"`
	EvidenceIDs []string `json:"evidenceIds,omitempty"`
	FindingID   string   `json:"findingId,omitempty"`
	// AssignmentID records which assignment produced an evidence event. It is
	// provenance metadata and is deliberately not part of hashEvent: legacy
	// rows keep the exact bytes the chain committed to, and the chain never
	// depends on a column added after it was written.
	AssignmentID string `json:"assignmentId,omitempty"`
	// Hash is the system-computed sha256 for this event (including PrevHash).
	// It is never taken from model output.
	Hash string `json:"hash,omitempty"`
	// PrevHash is the hash of the previous hashed event in this run. It is empty
	// on the first hashed event and on legacy rows.
	PrevHash string `json:"prevHash,omitempty"`
	// Verification and Unverified are derived on read for a finding event by
	// resolving FindingID. They are never stored: a legacy event without a
	// summary prefix still becomes unverified in memory on every read path.
	Verification string `json:"verification,omitempty"`
	Unverified   bool   `json:"unverified,omitempty"`
	// LegacyHash preserves a pre-chain hash written by older versions. Such a
	// value came from a model or an untrusted producer, so it is never treated
	// as a chain link; migration moves it here and clears Hash.
	LegacyHash string `json:"legacyHash,omitempty"`
}

// Finding is a structured intermediate product. Any worker may write one at
// any time; it is not a verified final verdict. Summary is the one-sentence
// graph-facing view; Detail holds the long evidence that only the executor
// needs.
type Finding struct {
	ID                 string            `json:"id"`
	RunID              string            `json:"runId"`
	TS                 string            `json:"ts"`
	Actor              string            `json:"actor"`
	Kind               string            `json:"kind"`
	Title              string            `json:"title"`
	Summary            string            `json:"summary,omitempty"`
	Detail             string            `json:"detail,omitempty"`
	FactKind           string            `json:"factKind,omitempty"`
	Data               map[string]string `json:"data,omitempty"`
	Target             string            `json:"target,omitempty"`
	Body               string            `json:"body,omitempty"`
	EvidenceIDs        []string          `json:"evidenceIds,omitempty"`
	SourceAssignmentID string            `json:"sourceAssignmentId,omitempty"`
	Status             string            `json:"status"`
	// Verification and Unverified are derived on read from EvidenceIDs and the
	// conclusion provenance marker. They are never stored: a producer cannot
	// claim verification without attaching evidence, and old rows get the same
	// treatment as new ones.
	Verification string `json:"verification,omitempty"`
	Unverified   bool   `json:"unverified"`
	// ProofMatch and ProofNote are advisory display hints: they compare
	// proof-shaped strings the finding claims with the text of its cited
	// evidence. They never participate in verification. An empty ProofNote
	// means the finding declared no proof-shaped string at all.
	ProofMatch bool   `json:"proofMatch,omitempty"`
	ProofNote  string `json:"proofNote,omitempty"`
}

// UnmarshalJSON tolerates non-string data values in planner/model output
// (arrays, objects, numbers, bools). The stored/API contract remains
// map[string]string: non-scalars become compact JSON strings. WorkerFinding has
// the same guard; planner findings previously rejected an entire plan because
// e.g. data.decoys was an array.
func (f *Finding) UnmarshalJSON(data []byte) error {
	type plain Finding
	aux := &struct {
		*plain
		Data map[string]any `json:"data"`
	}{plain: (*plain)(f)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if aux.Data != nil {
		f.Data = make(map[string]string, len(aux.Data))
		for key, value := range aux.Data {
			f.Data[key] = scalarString(value)
		}
	}
	return nil
}

// Goal is the run's acceptance condition. It is not a graph node.
type Goal struct {
	ID           string `json:"id"`
	RunID        string `json:"runId"`
	Description  string `json:"description"`
	Acceptance   string `json:"acceptance,omitempty"`
	Status       string `json:"status"`
	AchievedAt   string `json:"achievedAt,omitempty"`
	ReopenedAt   string `json:"reopenedAt,omitempty"`
	ReopenReason string `json:"reopenReason,omitempty"`
	CreatedAt    string `json:"createdAt"`
	UpdatedAt    string `json:"updatedAt"`
}

// PlanState is the material snapshot the scheduler compares. It is not a
// blackboard: it only stores counters and sequence numbers, never knowledge.
type PlanState struct {
	RunID           string
	LastSeq         int64
	FindingCount    int
	OpenAssignments int
	BootstrapDone   bool
	GoalStatus      string
}

// Checkpoint records the snapshot at which the planner last produced a plan.
type Checkpoint struct {
	RunID           string
	LastSeq         int64
	FindingCount    int
	OpenAssignments int
	BootstrapDone   bool
	GoalStatus      string
	UpdatedAt       string
}

// Filter narrows a timeline read. Zero values mean "no filter".
type Filter struct {
	Limit  int
	Kinds  []string
	Actor  string
	Target string
}

// Store persists timelines in the existing SQLite database.
type Store struct {
	st *store.Store
	// skipHashMigration is set for worker child processes: the dispatcher has
	// already run the one-time upgrade before spawning them.
	skipHashMigration bool
	// OnMessage is an optional observer invoked after a team message is
	// appended. The server uses it to push "team.message" over SSE; it never
	// changes what is stored or what the planner reads.
	OnMessage func(Message)
	// verifiedMu guards verifiedCache, the per-run snapshot of evidence ids
	// adopted by a verified finding. Messages stamps its page against this set;
	// without the cache every inbox poll re-read all findings on the run.
	verifiedMu    sync.Mutex
	verifiedCache map[string]verifiedEvidenceCacheEntry
	// subEventRetention is the configured per-assignment subtimeline cap.
	// 0 means keep every row; AppendSubEvent only prunes when >0.
	subEventRetention int
}

// verifiedEvidenceCacheEntry is valid while the run's finding/evidence shape is
// unchanged; the fingerprint is four cheap aggregate counters.
type verifiedEvidenceCacheEntry struct {
	fingerprint string
	ids         map[string]bool
}

// SetSubEventRetention configures how many retained tool subevents one
// assignment keeps. 0 (the zero value) retains everything.
func (s *Store) SetSubEventRetention(limit int) {
	if s == nil {
		return
	}
	if limit < 0 {
		limit = 0
	}
	s.subEventRetention = limit
}

// SubEventRetention reports the configured cap; 0 means unlimited.
func (s *Store) SubEventRetention() int {
	if s == nil {
		return 0
	}
	return s.subEventRetention
}

// New ensures the timeline tables exist and runs the one-time hash-chain
// upgrade. The dispatcher, server and CLI use this constructor.
func New(st *store.Store) (*Store, error) {
	return newStore(st, false)
}

// NewWorker opens the timeline for a worker child process. It ensures the
// schema but never runs the hash-chain migration: the dispatcher is responsible
// for it, and a worker must not scan the whole events table on startup (or race
// the parent's migration).
func NewWorker(st *store.Store) (*Store, error) {
	return newStore(st, true)
}

func newStore(st *store.Store, skipHashMigration bool) (*Store, error) {
	if st == nil {
		return nil, fmt.Errorf("timeline: nil store")
	}
	s := &Store{st: st, skipHashMigration: skipHashMigration}
	if err := s.ensureSchema(); err != nil {
		return nil, err
	}
	if err := backfillPrivateDeliveries(context.Background(), st); err != nil {
		return nil, err
	}
	return s, nil
}

// backfillPrivateDeliveries migrates legacy per-assignment delivery receipts
// into the durable private ledger exactly once. New private mail no longer
// writes legacy receipts, so rerunning this on every open would incorrectly
// mark unacked inbox mail as delivered.
func backfillPrivateDeliveries(ctx context.Context, st *store.Store) error {
	const marker = "migration:team_private_backfill_v1"
	return st.WithTx(func(tx *sql.Tx) error {
		var exists string
		err := tx.QueryRowContext(ctx, `SELECT value FROM timeline_meta WHERE key=?`, marker).Scan(&exists)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO timeline_team_private_delivered (run_id, recipient, message_seq, delivered_at)
			SELECT m.run_id, m.recipient, m.seq, d.delivered_at
			FROM timeline_team_deliveries d
			JOIN timeline_messages m ON m.run_id=d.run_id AND m.id=d.message_id
			WHERE m.visibility='private' AND m.recipient<>''`); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO timeline_meta (key, value) VALUES (?, '1')`, marker)
		return err
	})
}

const schema = `
CREATE TABLE IF NOT EXISTS timeline_events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	run_id TEXT NOT NULL,
	ts TEXT NOT NULL,
	actor TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	target TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL DEFAULT '',
	evidence_ids TEXT NOT NULL DEFAULT '[]',
	finding_id TEXT NOT NULL DEFAULT '',
	assignment_id TEXT NOT NULL DEFAULT '',
	hash TEXT NOT NULL DEFAULT '',
	prev_hash TEXT NOT NULL DEFAULT '',
	legacy_hash TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS timeline_events_run_ts ON timeline_events(run_id, ts, seq);

-- A run has exactly one origin event. Older DBs may contain duplicates from
-- concurrent snapshot loads; keep the first before creating the unique index.
DELETE FROM timeline_events
WHERE kind = 'run_started' AND seq NOT IN (
	SELECT MIN(seq) FROM timeline_events WHERE kind = 'run_started' GROUP BY run_id
);
CREATE UNIQUE INDEX IF NOT EXISTS timeline_events_run_origin
ON timeline_events(run_id) WHERE kind = 'run_started';

CREATE TABLE IF NOT EXISTS timeline_findings (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	run_id TEXT NOT NULL,
	ts TEXT NOT NULL,
	actor TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	title TEXT NOT NULL,
	summary TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT '',
	fact_kind TEXT NOT NULL DEFAULT '',
	data TEXT NOT NULL DEFAULT '{}',
	source_assignment_id TEXT NOT NULL DEFAULT '',
	target TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL DEFAULT '',
	evidence_ids TEXT NOT NULL DEFAULT '[]',
	status TEXT NOT NULL DEFAULT 'open'
);
CREATE INDEX IF NOT EXISTS timeline_findings_run_ts ON timeline_findings(run_id, ts, seq);

CREATE TABLE IF NOT EXISTS timeline_assignments (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	run_id TEXT NOT NULL,
	target TEXT NOT NULL DEFAULT '',
	objective TEXT NOT NULL,
	objective_kind TEXT NOT NULL DEFAULT 'recon',
	context TEXT NOT NULL DEFAULT '',
	phase TEXT NOT NULL DEFAULT 'solve',
	role TEXT NOT NULL DEFAULT 'solver',
	from_findings TEXT NOT NULL DEFAULT '[]',
	to_finding TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	worker TEXT NOT NULL DEFAULT '',
	claimed_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS timeline_assignments_run_status ON timeline_assignments(run_id, status, created_at, seq);

CREATE TABLE IF NOT EXISTS timeline_briefs (
	run_id TEXT PRIMARY KEY,
	revision INTEGER NOT NULL DEFAULT 0,
	goal TEXT NOT NULL DEFAULT '',
	frontier TEXT NOT NULL DEFAULT '',
	confirmed TEXT NOT NULL DEFAULT '',
	dead_ends TEXT NOT NULL DEFAULT '',
	next TEXT NOT NULL DEFAULT '',
	budget TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	updated_by TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS timeline_goals (
	id TEXT PRIMARY KEY,
	run_id TEXT NOT NULL UNIQUE,
	description TEXT NOT NULL,
	acceptance TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'open',
	achieved_at TEXT NOT NULL DEFAULT '',
	reopened_at TEXT NOT NULL DEFAULT '',
	reopen_reason TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS timeline_checkpoints (
	run_id TEXT PRIMARY KEY,
	last_seq INTEGER NOT NULL DEFAULT 0,
	finding_count INTEGER NOT NULL DEFAULT 0,
	open_assignments INTEGER NOT NULL DEFAULT 0,
	bootstrap_done INTEGER NOT NULL DEFAULT 0,
	goal_status TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);

-- The subtimeline is the per-assignment tool console. It is deliberately a
-- separate table: the planner/commander never reads it by default, so a long
-- tool loop cannot drown the decision timeline. Retention is enforced on write.
CREATE TABLE IF NOT EXISTS timeline_sub_events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	run_id TEXT NOT NULL,
	assignment_id TEXT NOT NULL,
	ts TEXT NOT NULL,
	tool TEXT NOT NULL DEFAULT '',
	args_summary TEXT NOT NULL DEFAULT '',
	result_summary TEXT NOT NULL DEFAULT '',
	exit_code INTEGER NOT NULL DEFAULT 0,
	has_exit INTEGER NOT NULL DEFAULT 0,
	stdout_bytes INTEGER NOT NULL DEFAULT 0,
	stderr_bytes INTEGER NOT NULL DEFAULT 0,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	raw_sha256 TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	private INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS timeline_sub_events_scope ON timeline_sub_events(run_id, assignment_id, seq);

-- Team-ops messages are append-only. Only a visibility/audience field decides
-- who may read one; there is no update or delete path. Messages are
-- coordination signals, never findings: adjudication still goes through
-- timeline_findings.
CREATE TABLE IF NOT EXISTS timeline_messages (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	run_id TEXT NOT NULL,
	ts TEXT NOT NULL,
	actor TEXT NOT NULL DEFAULT '',
	assignment_id TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	visibility TEXT NOT NULL DEFAULT 'broadcast',
	recipient TEXT NOT NULL DEFAULT '',
	text TEXT NOT NULL,
	evidence_ids TEXT NOT NULL DEFAULT '[]',
	domain TEXT NOT NULL DEFAULT '',
	intel_kind TEXT NOT NULL DEFAULT '',
	exploitable_on_peer INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS timeline_messages_run_seq ON timeline_messages(run_id, seq);

-- Private team-ops raw observations live in their own table, never in
-- timeline_events. Only the recipient (worker id or assignment id) and the
-- human console may read a row; the planner and other workers never see it.
CREATE TABLE IF NOT EXISTS timeline_private_evidence (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	run_id TEXT NOT NULL,
	ts TEXT NOT NULL,
	actor TEXT NOT NULL DEFAULT '',
	assignment_id TEXT NOT NULL DEFAULT '',
	recipient TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS timeline_private_evidence_scope
ON timeline_private_evidence(run_id, recipient, seq);

-- Trust is a mutable attention weight, not evidence. It is conditional on
-- (source, domain) and only sorts what is seen first.
CREATE TABLE IF NOT EXISTS timeline_team_trust (
	run_id TEXT NOT NULL,
	source TEXT NOT NULL,
	domain TEXT NOT NULL DEFAULT 'general',
	weight REAL NOT NULL DEFAULT 0.5,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (run_id, source, domain)
);

-- Delivery receipts feed the cross-branch latency metric. Append-only and
-- de-duplicated per (assignment, message).
CREATE TABLE IF NOT EXISTS timeline_team_deliveries (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id TEXT NOT NULL,
	assignment_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	delivered_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS timeline_team_deliveries_unique
ON timeline_team_deliveries(run_id, assignment_id, message_id);

-- Durable private-mail delivery ledger. Private messages are keyed by the
-- actual recipient token (worker slot or assignment id), so a later session of
-- the same worker can receive mail that arrived while it was offline, exactly
-- once. This table is outside the event hash chain.
CREATE TABLE IF NOT EXISTS timeline_team_private_delivered (
	run_id TEXT NOT NULL,
	recipient TEXT NOT NULL,
	message_seq INTEGER NOT NULL,
	delivered_at TEXT NOT NULL,
	PRIMARY KEY (run_id, recipient, message_seq)
);
-- In-flight delivery claims keyed by recipient+message. A crashed parent leaves
-- a claim that becomes reclaimable after a TTL; acked messages are marked in
-- the delivered table and their claim is removed.
CREATE TABLE IF NOT EXISTS timeline_team_private_claims (
	run_id TEXT NOT NULL,
	recipient TEXT NOT NULL,
	message_seq INTEGER NOT NULL,
	owner TEXT NOT NULL,
	claimed_at TEXT NOT NULL,
	PRIMARY KEY (run_id, recipient, message_seq)
);

-- One-time migration markers. A marker is written only after the corresponding
-- upgrade committed, so startup never rescans the events table and a worker
-- child process can skip the upgrade entirely.
CREATE TABLE IF NOT EXISTS timeline_meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL DEFAULT ''
);
`

func (s *Store) ensureSchema() error {
	if _, err := s.st.DB.Exec(schema); err != nil {
		return err
	}
	columns := []struct {
		table, column, ddl string
	}{
		{"timeline_assignments", "phase", "TEXT NOT NULL DEFAULT 'solve'"},
		{"timeline_assignments", "role", "TEXT NOT NULL DEFAULT 'solver'"},
		{"timeline_assignments", "objective_kind", "TEXT NOT NULL DEFAULT 'recon'"},
		{"timeline_assignments", "from_findings", "TEXT NOT NULL DEFAULT '[]'"},
		{"timeline_assignments", "to_finding", "TEXT NOT NULL DEFAULT ''"},
		{"timeline_findings", "summary", "TEXT NOT NULL DEFAULT ''"},
		{"timeline_findings", "detail", "TEXT NOT NULL DEFAULT ''"},
		{"timeline_findings", "fact_kind", "TEXT NOT NULL DEFAULT ''"},
		{"timeline_findings", "data", "TEXT NOT NULL DEFAULT '{}'"},
		{"timeline_findings", "source_assignment_id", "TEXT NOT NULL DEFAULT ''"},
		{"timeline_messages", "intel_kind", "TEXT NOT NULL DEFAULT ''"},
		{"timeline_messages", "exploitable_on_peer", "INTEGER NOT NULL DEFAULT 0"},
		{"timeline_events", "assignment_id", "TEXT NOT NULL DEFAULT ''"},
		{"timeline_events", "prev_hash", "TEXT NOT NULL DEFAULT ''"},
		{"timeline_events", "legacy_hash", "TEXT NOT NULL DEFAULT ''"},
		{"timeline_sub_events", "private", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, column := range columns {
		if err := s.ensureTimelineColumn(column.table, column.column, column.ddl); err != nil {
			return err
		}
	}
	// Upgrade DBs written before private observations were dropped at the
	// persistence boundary: an old build persisted the raw result of
	// read_private_evidence into the shared subtimeline. Mark those rows
	// private so the conclude digest and every other shared read skip them.
	if _, err := s.st.DB.Exec(`UPDATE timeline_sub_events
		SET private = 1
		WHERE tool = 'read_private_evidence' AND private = 0`); err != nil {
		return err
	}
	// Upgrade DBs written before the hash chain existed: older versions stored
	// whatever hash the model returned, so a non-empty value is not a chain
	// link. Move it to legacy_hash, clear hash/prev_hash, and let the chain
	// start at the first system-computed digest. Without this a legacy model
	// string became the chain origin and VerifyChain reported a false tamper.
	// The check validates each row against hashEvent, so a model-authored
	// 64-char lowercase hex value is migrated too instead of being mistaken for
	// a system digest by shape.
	//
	// This is a one-time upgrade guarded by timeline_meta: it touches every
	// event and must not run on every timeline.New (or in every worker child).
	if !s.skipHashMigration {
		done, err := s.hashMigrationDone()
		if err != nil {
			return err
		}
		if !done {
			if err := s.migrateLegacyEventHashes(); err != nil {
				return err
			}
			if err := s.markHashMigrationDone(); err != nil {
				return err
			}
		}
	}
	// Backfill the graph-facing fields from the old free-text body.
	if _, err := s.st.DB.Exec(`UPDATE timeline_findings
		SET summary = substr(body, 1, 200) WHERE summary = '' AND body <> ''`); err != nil {
		return err
	}
	if _, err := s.st.DB.Exec(`UPDATE timeline_findings
		SET detail = body WHERE detail = '' AND body <> ''`); err != nil {
		return err
	}
	if _, err := s.st.DB.Exec(`UPDATE timeline_findings
		SET fact_kind = kind WHERE fact_kind = ''`); err != nil {
		return err
	}
	// Keep one open row per (run,target,objective,from_findings). This runs
	// after the column migration; running it in the schema literal would fail
	// on old DBs and would wrongly collapse distinct exploration angles.
	if _, err := s.st.DB.Exec(`UPDATE timeline_assignments SET status = 'failed'
		WHERE status IN ('pending','running') AND seq NOT IN (
			SELECT MIN(seq) FROM timeline_assignments
			WHERE status IN ('pending','running')
			GROUP BY run_id, target, objective, from_findings
		)`); err != nil {
		return err
	}
	// Rebuild the partial unique index only if it predates from_findings.
	var indexSQL string
	indexErr := s.st.DB.QueryRow(
		`SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='index' AND name='timeline_assignments_open_unique'`).
		Scan(&indexSQL)
	if indexErr != nil && !errors.Is(indexErr, sql.ErrNoRows) {
		return indexErr
	}
	if !strings.Contains(indexSQL, "from_findings") {
		if _, err := s.st.DB.Exec(`DROP INDEX IF EXISTS timeline_assignments_open_unique`); err != nil {
			return err
		}
		if _, err := s.st.DB.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS timeline_assignments_open_unique
			ON timeline_assignments(run_id, target, objective, from_findings)
			WHERE status IN ('pending','running')`); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ensureTimelineColumn(table, column, ddl string) error {
	var count int
	query := fmt.Sprintf(`SELECT COUNT(*) FROM pragma_table_info('%s') WHERE name=?`, table)
	if err := s.st.DB.QueryRow(query, column).Scan(&count); err != nil {
		return fmt.Errorf("timeline: inspect %s.%s: %w", table, column, err)
	}
	if count > 0 {
		return nil
	}
	if _, err := s.st.DB.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, ddl)); err != nil {
		// A concurrent process may have added it between the PRAGMA and ALTER.
		var existing int
		if qerr := s.st.DB.QueryRow(query, column).Scan(&existing); qerr != nil || existing == 0 {
			return fmt.Errorf("timeline: add %s.%s: %w", table, column, err)
		}
	}
	return nil
}

// PlanState reads the current scheduler counters in one place.
func (s *Store) PlanState(ctx context.Context, runID string) (PlanState, error) {
	runID = clean(runID)
	state := PlanState{RunID: runID}
	if runID == "" {
		return state, ErrInvalid
	}
	if err := s.st.DB.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq),0) FROM timeline_events WHERE run_id=?`, runID).
		Scan(&state.LastSeq); err != nil {
		return state, err
	}
	if err := s.st.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM timeline_findings WHERE run_id=?`, runID).
		Scan(&state.FindingCount); err != nil {
		return state, err
	}
	if err := s.st.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM timeline_assignments WHERE run_id=? AND status IN (?,?)`,
		runID, AssignmentPending, AssignmentRunning).Scan(&state.OpenAssignments); err != nil {
		return state, err
	}
	var bootstrap int
	if err := s.st.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM timeline_events WHERE run_id=? AND kind IN (?,?)`,
		runID, EventBootstrapDone, EventBootstrapFailed).Scan(&bootstrap); err != nil {
		return state, err
	}
	state.BootstrapDone = bootstrap > 0
	if goal, err := s.Goal(ctx, runID); err == nil {
		state.GoalStatus = goal.Status
	} else if !errors.Is(err, ErrNotFound) {
		return state, err
	}
	return state, nil
}

// Checkpoint returns the last planner snapshot, or ErrNotFound.
func (s *Store) Checkpoint(ctx context.Context, runID string) (Checkpoint, error) {
	var cp Checkpoint
	var bootstrap int
	err := s.st.DB.QueryRowContext(ctx, `SELECT run_id, last_seq, finding_count, open_assignments,
		bootstrap_done, goal_status, updated_at FROM timeline_checkpoints WHERE run_id=?`, clean(runID)).
		Scan(&cp.RunID, &cp.LastSeq, &cp.FindingCount, &cp.OpenAssignments,
			&bootstrap, &cp.GoalStatus, &cp.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Checkpoint{}, ErrNotFound
	}
	if err != nil {
		return Checkpoint{}, err
	}
	cp.BootstrapDone = bootstrap != 0
	return cp, nil
}

// SaveCheckpoint records the planner dispatch snapshot.
func (s *Store) SaveCheckpoint(ctx context.Context, cp Checkpoint) error {
	if strings.TrimSpace(cp.RunID) == "" {
		return ErrInvalid
	}
	bootstrap := 0
	if cp.BootstrapDone {
		bootstrap = 1
	}
	ts := now()
	_, err := s.st.DB.ExecContext(ctx, `INSERT INTO timeline_checkpoints
		(run_id, last_seq, finding_count, open_assignments, bootstrap_done, goal_status, updated_at)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(run_id) DO UPDATE SET
			last_seq=excluded.last_seq, finding_count=excluded.finding_count,
			open_assignments=excluded.open_assignments, bootstrap_done=excluded.bootstrap_done,
			goal_status=excluded.goal_status, updated_at=excluded.updated_at`,
		cp.RunID, cp.LastSeq, cp.FindingCount, cp.OpenAssignments, bootstrap, cp.GoalStatus, ts)
	return err
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func idsJSON(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	raw, _ := json.Marshal(ids)
	return string(raw)
}

func parseIDs(text string) []string {
	var ids []string
	if err := json.Unmarshal([]byte(text), &ids); err != nil || ids == nil {
		return []string{}
	}
	return ids
}

func mapJSON(data map[string]string) string {
	if len(data) == 0 {
		return "{}"
	}
	raw, _ := json.Marshal(data)
	return string(raw)
}

func parseMap(text string) map[string]string {
	out := map[string]string{}
	if err := json.Unmarshal([]byte(text), &out); err != nil || out == nil {
		return map[string]string{}
	}
	return out
}

func clean(value string) string { return strings.TrimSpace(value) }

// isUniqueConstraint reports whether err came from a UNIQUE constraint, which
// is how a concurrent EnsureGoal/Assign create loses the race safely.
func isUniqueConstraint(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "unique constraint failed")
}

// Append writes one immutable timeline event. The hash chain is computed here,
// in the same transaction that selects the previous hash, so a caller can never
// supply or forge the digest.
func (s *Store) Append(ctx context.Context, event Event) (Event, error) {
	event.RunID = clean(event.RunID)
	event.Kind = clean(event.Kind)
	event.Actor = clean(event.Actor)
	if event.RunID == "" || event.Kind == "" {
		return Event{}, ErrInvalid
	}
	if event.ID == "" {
		event.ID = store.NewID("event")
	}
	if event.TS == "" {
		event.TS = now()
	}
	err := s.st.WithTx(func(tx *sql.Tx) error {
		return appendEventTx(tx, &event)
	})
	if err != nil {
		return Event{}, err
	}
	return event, nil
}

// appendRunOrigin inserts the run's single run_started event and records its
// hash in timeline_meta as the run's genesis anchor, in the same transaction.
// The anchor is independent of the event row, so rewriting run_started (its
// scope/authorization body included) cannot pass VerifyChainWithGenesis even if
// every successor hash is recomputed. Only creation writes the anchor; legacy
// runs are never backfilled, so they keep verifying as legacy.
func (s *Store) appendRunOrigin(ctx context.Context, event Event) (Event, error) {
	event.RunID = clean(event.RunID)
	event.Kind = EventRunStarted
	event.Actor = clean(event.Actor)
	if event.RunID == "" {
		return Event{}, ErrInvalid
	}
	if event.ID == "" {
		event.ID = store.NewID("event")
	}
	if event.TS == "" {
		event.TS = now()
	}
	err := s.st.WithTx(func(tx *sql.Tx) error {
		if err := appendEventTx(tx, &event); err != nil {
			return err
		}
		// DO NOTHING: if a conflicting run_started already committed, its
		// anchor must win; a concurrent loser's transaction rolls back here.
		_, err := tx.Exec(`INSERT INTO timeline_meta(key, value) VALUES(?, ?)
			ON CONFLICT(key) DO NOTHING`, genesisKey(event.RunID), event.Hash)
		return err
	})
	if err != nil {
		return Event{}, err
	}
	return event, nil
}

// appendEventTx links an event into the run's hash chain and inserts it. Every
// write path (Append, AddFinding, goal transitions) goes through this helper.
func appendEventTx(tx *sql.Tx, event *Event) error {
	prev, err := lastEventHashTx(tx, event.RunID)
	if err != nil {
		return err
	}
	event.PrevHash = prev
	event.Hash = hashEvent(prev, *event)
	return insertEventTx(tx, *event)
}

// lastEventHashTx returns the newest system-computed chain hash for a run. A
// legacy non-hex hash is not a chain link: migration moves it aside, and this
// filter keeps it from becoming the origin even on an unmigrated row.
func lastEventHashTx(tx *sql.Tx, runID string) (string, error) {
	var hash string
	err := tx.QueryRow(`SELECT hash FROM timeline_events
		WHERE run_id=? AND hash <> '' AND length(hash)=64
		  AND hash NOT GLOB '*[^0-9a-f]*'
		ORDER BY seq DESC LIMIT 1`, clean(runID)).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return hash, err
}

// List returns the timeline in chronological order with the derived
// verification fields filled. It never changes the stored Summary/Body text.
func (s *Store) List(ctx context.Context, runID string, filter Filter) ([]Event, error) {
	events, err := s.listRaw(ctx, runID, filter)
	if err != nil {
		return nil, err
	}
	if err := s.stampEventVerification(ctx, runID, events); err != nil {
		return nil, err
	}
	return events, nil
}

// listRaw reads events without resolving finding verification. The hash-chain
// verifier must use this path: any read-time decoration of Summary/Body would
// make the recomputed digest differ from the stored one.
func (s *Store) listRaw(ctx context.Context, runID string, filter Filter) ([]Event, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, ErrInvalid
	}
	query := `SELECT id, run_id, ts, seq, actor, kind, target, summary, body, evidence_ids, finding_id, assignment_id, hash, prev_hash, legacy_hash
		FROM timeline_events WHERE run_id=?`
	args := []any{runID}
	if len(filter.Kinds) > 0 {
		placeholders := make([]string, 0, len(filter.Kinds))
		for _, kind := range filter.Kinds {
			placeholders = append(placeholders, "?")
			args = append(args, clean(kind))
		}
		query += " AND kind IN (" + strings.Join(placeholders, ",") + ")"
	}
	if filter.Actor != "" {
		query += " AND actor=?"
		args = append(args, clean(filter.Actor))
	}
	if filter.Target != "" {
		query += " AND target=?"
		args = append(args, clean(filter.Target))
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
	events := []Event{}
	for rows.Next() {
		var event Event
		var evidence string
		if err := rows.Scan(&event.ID, &event.RunID, &event.TS, &event.Seq, &event.Actor, &event.Kind,
			&event.Target, &event.Summary, &event.Body, &evidence, &event.FindingID, &event.AssignmentID,
			&event.Hash, &event.PrevHash, &event.LegacyHash); err != nil {
			return nil, err
		}
		event.EvidenceIDs = parseIDs(evidence)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if filter.Limit > 0 {
		for left, right := 0, len(events)-1; left < right; left, right = left+1, right-1 {
			events[left], events[right] = events[right], events[left]
		}
	}
	return events, nil
}

// SnapshotEvents returns the newest limit events in chronological order and
// verifies the run's full hash chain from the same raw read. A chain mismatch is
// returned separately so the console can still display the readable timeline;
// only a database failure is fatal. The display slice is stamped once, so a
// snapshot costs one raw event scan, one finding IN query and one evidence IN
// query instead of two full List calls plus N/20 finding lookups.
func (s *Store) SnapshotEvents(ctx context.Context, runID string, limit int) ([]Event, error, error) {
	all, err := s.listRaw(ctx, runID, Filter{})
	if err != nil {
		return nil, nil, err
	}
	genesis, err := s.GenesisHash(ctx, runID)
	if err != nil {
		return nil, nil, err
	}
	chainErr := VerifyChainWithGenesis(all, genesis)
	if limit > 0 && len(all) > limit {
		all = all[len(all)-limit:]
	}
	if err := s.stampEventVerification(ctx, runID, all); err != nil {
		return nil, nil, err
	}
	return all, chainErr, nil
}

// Evidence ids are resolved through evidenceFactsForFindings, never through an
// "id exists" helper: existence alone is not verification.

// eventsByIDMap returns the named events of a run, keyed by id. It is used to
// give a teammate a short preview of the raw evidence behind a message. It is
// separate from the bounded EventsByIDs projection used by the console. The
// returned events carry the derived Unverified flag so the preview can render
// [unverified] without rewriting the stored text.
func (s *Store) eventsByIDMap(ctx context.Context, runID string, ids []string) (map[string]Event, error) {
	out := map[string]Event{}
	cleaned := cleanIDs(ids)
	if len(cleaned) == 0 {
		return out, nil
	}
	placeholders := make([]string, 0, len(cleaned))
	args := make([]any, 0, len(cleaned)+1)
	args = append(args, clean(runID))
	for _, id := range cleaned {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	rows, err := s.st.DB.QueryContext(ctx,
		`SELECT id, run_id, ts, actor, kind, target, summary, body, evidence_ids, finding_id, assignment_id, hash
		FROM timeline_events WHERE run_id=? AND id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var event Event
		var evidence string
		if err := rows.Scan(&event.ID, &event.RunID, &event.TS, &event.Actor, &event.Kind,
			&event.Target, &event.Summary, &event.Body, &evidence, &event.FindingID,
			&event.AssignmentID, &event.Hash); err != nil {
			return out, err
		}
		event.EvidenceIDs = parseIDs(evidence)
		out[event.ID] = event
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	list := make([]Event, 0, len(out))
	for _, event := range out {
		list = append(list, event)
	}
	if err := s.stampEventVerification(ctx, clean(runID), list); err != nil {
		return nil, err
	}
	for _, event := range list {
		out[event.ID] = event
	}
	return out, nil
}

// ExistingFindingIDs returns the subset of ids that name real findings on the
// run. The orchestrator uses it to validate an intent's `from` facts.
func (s *Store) ExistingFindingIDs(ctx context.Context, runID string, ids []string) (map[string]struct{}, error) {
	existing := map[string]struct{}{}
	cleaned := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = clean(id); id != "" {
			cleaned = append(cleaned, id)
		}
	}
	if len(cleaned) == 0 {
		return existing, nil
	}
	placeholders := make([]string, 0, len(cleaned))
	args := make([]any, 0, len(cleaned)+1)
	args = append(args, clean(runID))
	for _, id := range cleaned {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	rows, err := s.st.DB.QueryContext(ctx,
		`SELECT id FROM timeline_findings WHERE run_id=? AND id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		existing[id] = struct{}{}
	}
	return existing, rows.Err()
}

// AddFinding writes a finding and the corresponding timeline event atomically.
func (s *Store) AddFinding(ctx context.Context, finding Finding) (Finding, error) {
	finding.RunID = clean(finding.RunID)
	finding.Kind = clean(finding.Kind)
	finding.Title = clean(finding.Title)
	if finding.RunID == "" || finding.Kind == "" || finding.Title == "" {
		return Finding{}, ErrInvalid
	}
	finding.Summary = clean(finding.Summary)
	finding.Detail = clean(finding.Detail)
	finding.FactKind = clean(finding.FactKind)
	finding.SourceAssignmentID = clean(finding.SourceAssignmentID)
	if finding.Summary == "" {
		finding.Summary = clipText(finding.Body, 200)
		if finding.Summary == "" {
			finding.Summary = clipText(finding.Detail, 200)
		}
	}
	if finding.Detail == "" {
		finding.Detail = finding.Body
	}
	if finding.Body == "" {
		finding.Body = finding.Detail
	}
	if finding.FactKind == "" {
		finding.FactKind = finding.Kind
	}
	if finding.Data == nil {
		finding.Data = map[string]string{}
	}
	if finding.ID == "" {
		finding.ID = store.NewID("finding")
	}
	if finding.TS == "" {
		finding.TS = now()
	}
	if finding.Status == "" {
		finding.Status = StatusOpen
	}
	// Verification is computed from the real evidence rows before the write so
	// the stored event carries the same text marker a later read derives. A
	// bogus evidence id still lands in EvidenceIDs, but it is unverified here
	// and on every subsequent read. The proof hint is advisory only and never
	// changes the verification result.
	facts, err := s.evidenceFactsForFindings(ctx, finding.RunID, []Finding{finding}, nil)
	if err != nil {
		return Finding{}, err
	}
	verified := facts.findingVerified(finding)
	finding.ProofMatch, finding.ProofNote = facts.findingProofHint(finding)
	err = s.st.WithTx(func(tx *sql.Tx) error {
		if err := insertFindingTx(tx, finding); err != nil {
			return err
		}
		// The main timeline event is another read path. A finding without
		// evidence is unverified, so its event summary/body must carry the
		// marker even for readers that never load the finding row.
		summary := finding.Title
		body := finding.Body
		if !verified {
			if !strings.HasPrefix(strings.TrimSpace(summary), "[unverified") {
				summary = findingEventUnverifiedPrefix + summary
			}
			if body != "" && !strings.HasPrefix(strings.TrimSpace(body), "[unverified") {
				body = findingEventUnverifiedBodyLabel + body
			}
		}
		event := Event{
			ID: store.NewID("event"), RunID: finding.RunID, TS: finding.TS,
			Actor: finding.Actor, Kind: EventFinding, Target: finding.Target,
			Summary: summary, Body: body, EvidenceIDs: finding.EvidenceIDs,
			FindingID: finding.ID,
		}
		return appendEventTx(tx, &event)
	})
	if err != nil {
		return Finding{}, err
	}
	if verified {
		finding.Verification = findingVerificationVerified
	} else {
		finding.Verification = findingVerificationUnverified
		finding.Unverified = true
	}
	return finding, nil
}

// Findings returns findings in chronological order. With a positive limit it
// returns the newest N findings (still in chronological order), not the oldest.
func (s *Store) Findings(ctx context.Context, runID string, limit int) ([]Finding, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, ErrInvalid
	}
	query := `SELECT id, run_id, ts, actor, kind, title, summary, detail, fact_kind, data,
		source_assignment_id, target, body, evidence_ids, status
		FROM timeline_findings WHERE run_id=?`
	args := []any{runID}
	if limit > 0 {
		query += " ORDER BY seq DESC LIMIT ?"
		args = append(args, limit)
	} else {
		query += " ORDER BY seq ASC"
	}
	rows, err := s.st.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	findings := []Finding{}
	for rows.Next() {
		var finding Finding
		var evidence, data string
		if err := rows.Scan(&finding.ID, &finding.RunID, &finding.TS, &finding.Actor, &finding.Kind,
			&finding.Title, &finding.Summary, &finding.Detail, &finding.FactKind, &data,
			&finding.SourceAssignmentID, &finding.Target, &finding.Body, &evidence, &finding.Status); err != nil {
			return nil, err
		}
		finding.Data = parseMap(data)
		finding.EvidenceIDs = parseIDs(evidence)
		findings = append(findings, finding)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.stampFindingsVerification(ctx, runID, findings); err != nil {
		return nil, err
	}
	if limit > 0 {
		for left, right := 0, len(findings)-1; left < right; left, right = left+1, right-1 {
			findings[left], findings[right] = findings[right], findings[left]
		}
	}
	return findings, nil
}

// EnsureGoal creates the run's goal if it does not exist. The insert and its
// timeline event are written in one transaction, and a run_id UNIQUE race with
// a concurrent caller is resolved by re-reading the winning row.
func (s *Store) EnsureGoal(ctx context.Context, runID, description, acceptance string) (Goal, error) {
	runID = clean(runID)
	description = clean(description)
	if runID == "" || description == "" {
		return Goal{}, ErrInvalid
	}
	goal, err := s.Goal(ctx, runID)
	if err == nil {
		return goal, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Goal{}, err
	}
	ts := now()
	goal = Goal{
		ID: store.NewID("goal"), RunID: runID, Description: description,
		Acceptance: acceptance, Status: GoalOpen, CreatedAt: ts, UpdatedAt: ts,
	}
	err = s.st.WithTx(func(tx *sql.Tx) error {
		// Re-check inside the transaction: another caller may have created the
		// goal between our read and this write.
		existing, getErr := scanGoal(tx.QueryRowContext(ctx, `SELECT id, run_id, description, acceptance, status,
			achieved_at, reopened_at, reopen_reason, created_at, updated_at
			FROM timeline_goals WHERE run_id=?`, runID))
		if getErr == nil {
			goal = existing
			return nil
		}
		if !errors.Is(getErr, ErrNotFound) {
			return getErr
		}
		if _, execErr := tx.ExecContext(ctx, `INSERT INTO timeline_goals
			(id, run_id, description, acceptance, status, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?)`,
			goal.ID, goal.RunID, goal.Description, goal.Acceptance, goal.Status, goal.CreatedAt, goal.UpdatedAt); execErr != nil {
			return execErr
		}
		event := Event{
			ID: store.NewID("event"), RunID: runID, TS: ts, Actor: "human", Kind: EventGoal,
			Summary: description, Body: acceptance,
		}
		return appendEventTx(tx, &event)
	})
	if err != nil {
		// The UNIQUE(run_id) constraint is the safe loser of a creation race:
		// adopt the goal the winner wrote instead of surfacing a raw SQL error.
		if isUniqueConstraint(err) {
			if winner, getErr := s.Goal(ctx, runID); getErr == nil {
				return winner, nil
			}
		}
		return Goal{}, err
	}
	return goal, nil
}

// Origin returns the run's run_started event. The event body is the starting
// scope (scope/target/authorization); it is not the goal.
func (s *Store) Origin(ctx context.Context, runID string) (Event, error) {
	events, err := s.List(ctx, runID, Filter{Kinds: []string{EventRunStarted}, Limit: 1})
	if err != nil {
		return Event{}, err
	}
	if len(events) == 0 {
		return Event{}, ErrNotFound
	}
	return events[0], nil
}

// Goal returns the run's goal.
func (s *Store) Goal(ctx context.Context, runID string) (Goal, error) {
	var goal Goal
	err := s.st.DB.QueryRowContext(ctx, `SELECT id, run_id, description, acceptance, status,
		achieved_at, reopened_at, reopen_reason, created_at, updated_at
		FROM timeline_goals WHERE run_id=?`, clean(runID)).Scan(
		&goal.ID, &goal.RunID, &goal.Description, &goal.Acceptance, &goal.Status,
		&goal.AchievedAt, &goal.ReopenedAt, &goal.ReopenReason, &goal.CreatedAt, &goal.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Goal{}, ErrNotFound
	}
	if err != nil {
		return Goal{}, err
	}
	return goal, nil
}

// AchieveGoal marks the goal achieved and appends an event.
func (s *Store) AchieveGoal(ctx context.Context, runID, actor, summary string) (Goal, error) {
	ts := now()
	var goal Goal
	err := s.st.WithTx(func(tx *sql.Tx) error {
		current, err := scanGoal(tx.QueryRowContext(ctx, `SELECT id, run_id, description, acceptance, status,
			achieved_at, reopened_at, reopen_reason, created_at, updated_at
			FROM timeline_goals WHERE run_id=?`, clean(runID)))
		if err != nil {
			return err
		}
		if current.Status == GoalAchieved {
			return ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `UPDATE timeline_goals SET status=?, achieved_at=?,
			reopened_at='', reopen_reason='', updated_at=? WHERE run_id=?`,
			GoalAchieved, ts, ts, current.RunID); err != nil {
			return err
		}
		goal = current
		goal.Status = GoalAchieved
		goal.AchievedAt = ts
		goal.ReopenedAt = ""
		goal.ReopenReason = ""
		goal.UpdatedAt = ts
		event := Event{
			ID: store.NewID("event"), RunID: current.RunID, TS: ts, Actor: actor,
			Kind: EventGoalAchieved, Summary: summary,
		}
		return appendEventTx(tx, &event)
	})
	if err != nil {
		return Goal{}, err
	}
	return goal, nil
}

// ReopenGoal reopens an achieved goal with a correction finding. Findings and
// evidence are never deleted; the reason is appended to the timeline.
func (s *Store) ReopenGoal(ctx context.Context, runID, actor, reason string) (Goal, error) {
	reason = clean(reason)
	if reason == "" {
		return Goal{}, ErrInvalid
	}
	ts := now()
	var goal Goal
	err := s.st.WithTx(func(tx *sql.Tx) error {
		current, err := scanGoal(tx.QueryRowContext(ctx, `SELECT id, run_id, description, acceptance, status,
			achieved_at, reopened_at, reopen_reason, created_at, updated_at
			FROM timeline_goals WHERE run_id=?`, clean(runID)))
		if err != nil {
			return err
		}
		if current.Status != GoalAchieved {
			return ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `UPDATE timeline_goals SET status=?, reopened_at=?,
			reopen_reason=?, achieved_at='', updated_at=? WHERE run_id=?`,
			GoalOpen, ts, reason, ts, current.RunID); err != nil {
			return err
		}
		goal = current
		goal.Status = GoalOpen
		goal.AchievedAt = ""
		goal.ReopenedAt = ts
		goal.ReopenReason = reason
		goal.UpdatedAt = ts
		correction := Finding{
			ID: store.NewID("finding"), RunID: current.RunID, TS: ts, Actor: actor,
			Kind: FindingCorrection, Title: "Goal reopened", Summary: reason, Detail: reason,
			FactKind: FindingCorrection, Body: reason, Status: StatusOpen,
		}
		if err := insertFindingTx(tx, correction); err != nil {
			return err
		}
		event := Event{
			ID: store.NewID("event"), RunID: current.RunID, TS: ts, Actor: actor,
			Kind: EventGoalReopened, Summary: "goal reopened", Body: reason,
			FindingID: correction.ID,
		}
		if err := appendEventTx(tx, &event); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return Goal{}, err
	}
	return goal, nil
}

func scanGoal(row *sql.Row) (Goal, error) {
	var goal Goal
	err := row.Scan(&goal.ID, &goal.RunID, &goal.Description, &goal.Acceptance, &goal.Status,
		&goal.AchievedAt, &goal.ReopenedAt, &goal.ReopenReason, &goal.CreatedAt, &goal.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Goal{}, ErrNotFound
	}
	return goal, err
}

func insertFindingTx(tx *sql.Tx, finding Finding) error {
	_, err := tx.Exec(`INSERT INTO timeline_findings
		(id, run_id, ts, actor, kind, title, summary, detail, fact_kind, data,
		 source_assignment_id, target, body, evidence_ids, status)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		finding.ID, finding.RunID, finding.TS, finding.Actor, finding.Kind,
		finding.Title, finding.Summary, finding.Detail, finding.FactKind, mapJSON(finding.Data),
		finding.SourceAssignmentID, finding.Target, finding.Body,
		idsJSON(finding.EvidenceIDs), finding.Status)
	return err
}

func insertEventTx(tx *sql.Tx, event Event) error {
	_, err := tx.Exec(`INSERT INTO timeline_events
		(id, run_id, ts, actor, kind, target, summary, body, evidence_ids, finding_id, assignment_id, hash, prev_hash)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		event.ID, event.RunID, event.TS, event.Actor, event.Kind,
		event.Target, event.Summary, event.Body, idsJSON(event.EvidenceIDs),
		event.FindingID, event.AssignmentID, event.Hash, event.PrevHash)
	return err
}
