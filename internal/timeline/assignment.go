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

// DefaultAssignmentLease is how long a running assignment may stay claimed
// before another worker may reclaim it. This is deliberately simpler than a
// heartbeat protocol: one timestamp is enough for a single dispatcher.
const DefaultAssignmentLease = 30 * time.Minute

// Assignment status values. An assignment is the unit of work handed to one
// generic worker; it is not a role and not a graph node.
const (
	AssignmentPending  = "pending"
	AssignmentRunning  = "running"
	AssignmentDone     = "done"
	AssignmentFailed   = "failed"
	AssignmentCanceled = "canceled"
)

const (
	AssignmentPhaseSolve     = "solve"
	AssignmentPhaseBootstrap = "bootstrap"
)

// ObjectiveKind is a free-form label for the kind of work an assignment does.
// The war room groups by it (attack/defend first) so the planner can allocate
// resources without giving anyone a fixed role: the label describes the
// objective, not the worker.
const (
	ObjectiveKindAttack = "attack"
	ObjectiveKindDefend = "defend"
	ObjectiveKindRecon  = "recon"
)

// NormalizeObjectiveKind keeps an explicit label and defaults an unlabeled
// assignment to recon. Unknown free-form labels are preserved.
func NormalizeObjectiveKind(kind string) string {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		return ObjectiveKindRecon
	}
	return kind
}

// Assignment is one concrete piece of work on the timeline. FromFindings are
// the fact IDs this intent depends on; ToFinding is the fact it produced.
type Assignment struct {
	ID        string `json:"id"`
	RunID     string `json:"runId"`
	Target    string `json:"target"`
	Objective string `json:"objective"`
	Context   string `json:"context,omitempty"`
	Phase     string `json:"phase,omitempty"`
	// ObjectiveKind labels what the work is (attack/defend/recon or free
	// text). It is not a role: any worker may claim any objective kind.
	ObjectiveKind string   `json:"objectiveKind,omitempty"`
	Role          string   `json:"role,omitempty"`
	FromFindings  []string `json:"fromFindings,omitempty"`
	ToFinding     string   `json:"toFinding,omitempty"`
	Status        string   `json:"status"`
	Worker        string   `json:"worker,omitempty"`
	ClaimedAt     string   `json:"claimedAt,omitempty"`
	CreatedAt     string   `json:"createdAt"`
	UpdatedAt     string   `json:"updatedAt"`
}

// AssignmentDraft is what an orchestrator proposes.
type AssignmentDraft struct {
	Target        string   `json:"target"`
	Objective     string   `json:"objective"`
	ObjectiveKind string   `json:"objectiveKind,omitempty"`
	Context       string   `json:"context,omitempty"`
	Phase         string   `json:"phase,omitempty"`
	Role          string   `json:"role,omitempty"`
	FromFindings  []string `json:"from,omitempty"`
}

// Assign adds one work item, deduplicating open items with the same target and
// objective. Dedupe and insert happen in one transaction so two concurrent
// callers can never create duplicate rows for the same open objective.
func (s *Store) Assign(ctx context.Context, runID string, draft AssignmentDraft) (Assignment, error) {
	runID = clean(runID)
	target := clean(draft.Target)
	objective := clean(draft.Objective)
	phase := strings.TrimSpace(draft.Phase)
	if phase == "" {
		phase = AssignmentPhaseSolve
	}
	role := strings.TrimSpace(draft.Role)
	if role == "" {
		role = "solver"
	}
	objectiveKind := NormalizeObjectiveKind(draft.ObjectiveKind)
	from := make([]string, 0, len(draft.FromFindings))
	seen := map[string]bool{}
	for _, id := range draft.FromFindings {
		id = clean(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		from = append(from, id)
	}
	sort.Strings(from)
	fromJSON := idsJSON(from)
	if runID == "" || objective == "" {
		return Assignment{}, ErrInvalid
	}
	// The FromFindings gate lives here as well as in the orchestrator, so a
	// direct Store.Assign (CLI, import, internal tool, a future API) cannot turn
	// an unverified or bogus-evidence finding into an assignment source. The
	// same evidenceFacts validation as every read path decides what survives.
	verified, err := s.verifiedFindingIDs(ctx, runID, from)
	if err != nil {
		return Assignment{}, err
	}
	from = verified
	sort.Strings(from)
	fromJSON = idsJSON(from)
	ts := now()
	var assignment Assignment
	err = s.st.WithTx(func(tx *sql.Tx) error {
		existing, err := scanAssignment(tx.QueryRowContext(ctx, `SELECT id, run_id, target, objective, objective_kind, context, phase, role,
			from_findings, to_finding, status, worker, claimed_at, created_at, updated_at FROM timeline_assignments
			WHERE run_id=? AND target=? AND objective=? AND from_findings=? AND status IN (?,?)
			ORDER BY created_at, seq LIMIT 1`,
			runID, target, objective, fromJSON, AssignmentPending, AssignmentRunning))
		if err == nil {
			assignment = existing
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		assignment = Assignment{
			ID: store.NewID("assign"), RunID: runID, Target: target, Objective: objective,
			ObjectiveKind: objectiveKind, Context: draft.Context, Phase: phase, Role: role,
			FromFindings: from, Status: AssignmentPending, CreatedAt: ts, UpdatedAt: ts,
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO timeline_assignments
			(id, run_id, target, objective, objective_kind, context, phase, role, from_findings, to_finding,
			 status, worker, claimed_at, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,'',?,'','',?,?)`,
			assignment.ID, assignment.RunID, assignment.Target, assignment.Objective,
			assignment.ObjectiveKind, assignment.Context, assignment.Phase, assignment.Role, fromJSON,
			assignment.Status, assignment.CreatedAt, assignment.UpdatedAt); err != nil {
			return err
		}
		event := Event{
			ID: store.NewID("event"), RunID: runID, TS: ts, Actor: "orchestrator",
			Kind: EventAssignment, Target: target, Summary: objective, Body: draft.Context,
		}
		return appendEventTx(tx, &event)
	})
	if err != nil {
		return Assignment{}, err
	}
	return assignment, nil
}

// ReleaseOrphanedAssignments returns running assignments of runs that are not
// active to the queue. After a restart a paused run has no live worker, so
// leaving its assignments claimed would block the queue for the full lease.
func (s *Store) ReleaseOrphanedAssignments(ctx context.Context) (int, error) {
	rows, err := s.st.DB.QueryContext(ctx, `SELECT id FROM runs WHERE status <> ?`, "active")
	if err != nil {
		return 0, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	total := 0
	for _, id := range ids {
		released, err := s.ReleaseRunAssignments(ctx, id)
		if err != nil {
			return total, err
		}
		total += released
	}
	return total, nil
}

// ReleaseRunAssignments releases the running assignments of one run. The CLI
// uses it because it drives a run whose status may still be active after the
// previous process died.
func (s *Store) ReleaseRunAssignments(ctx context.Context, runID string) (int, error) {
	runID = clean(runID)
	if runID == "" {
		return 0, ErrInvalid
	}
	type orphan struct {
		id, target, objective string
	}
	var orphans []orphan
	if err := s.st.WithTx(func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, target, objective
			FROM timeline_assignments WHERE run_id=? AND status=?`, runID, AssignmentRunning)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item orphan
			if err := rows.Scan(&item.id, &item.target, &item.objective); err != nil {
				return err
			}
			orphans = append(orphans, item)
		}
		return rows.Err()
	}); err != nil {
		return 0, err
	}
	if len(orphans) == 0 {
		return 0, nil
	}
	ts := now()
	released := 0
	err := s.st.WithTx(func(tx *sql.Tx) error {
		for _, item := range orphans {
			res, err := tx.ExecContext(ctx, `UPDATE timeline_assignments
				SET status=?, worker='', claimed_at='', updated_at=? WHERE id=? AND status=?`,
				AssignmentPending, ts, item.id, AssignmentRunning)
			if err != nil {
				return err
			}
			// A worker may have finished the assignment between the read above
			// and this update. Only record the release when the row was still
			// running, otherwise the timeline would contradict itself.
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			released++
			event := Event{
				ID: store.NewID("event"), RunID: runID, TS: ts, Actor: "orchestrator",
				Kind: EventAssignmentReleased, Target: item.target,
				Summary: "assignment released after restart", Body: item.objective,
			}
			if err := appendEventTx(tx, &event); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return released, nil
}

// HeartbeatAssignment refreshes a running assignment's lease so a long worker
// run is not treated as stale. It returns ErrConflict when the caller no longer
// owns the assignment (it was completed, failed, or reclaimed).
func (s *Store) HeartbeatAssignment(ctx context.Context, assignmentID, worker string) error {
	assignmentID = clean(assignmentID)
	worker = clean(worker)
	if assignmentID == "" || worker == "" {
		return ErrInvalid
	}
	ts := now()
	res, err := s.st.DB.ExecContext(ctx, `UPDATE timeline_assignments SET claimed_at=?, updated_at=?
		WHERE id=? AND worker=? AND status=?`,
		ts, ts, assignmentID, worker, AssignmentRunning)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	return nil
}

// LinkAssignmentFact records the fact an intent produced. It runs while the
// assignment is still owned by this worker; a lost claim returns ErrConflict.
func (s *Store) LinkAssignmentFact(ctx context.Context, assignmentID, worker, findingID string) error {
	assignmentID = clean(assignmentID)
	worker = clean(worker)
	findingID = clean(findingID)
	if assignmentID == "" || worker == "" || findingID == "" {
		return ErrInvalid
	}
	res, err := s.st.DB.ExecContext(ctx, `UPDATE timeline_assignments SET to_finding=?, updated_at=?
		WHERE id=? AND worker=? AND status=?`,
		findingID, now(), assignmentID, worker, AssignmentRunning)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	return nil
}

// CancelRun fails every pending/running assignment of a run and records the
// cancellation on the timeline. It never touches a task error column.
func (s *Store) CancelRun(ctx context.Context, runID string) (int, error) {
	runID = clean(runID)
	if runID == "" {
		return 0, ErrInvalid
	}
	ts := now()
	type openAssignment struct {
		id, target, objective string
	}
	var open []openAssignment
	err := s.st.WithTx(func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, target, objective FROM timeline_assignments
			WHERE run_id=? AND status IN (?,?) ORDER BY created_at, seq`,
			runID, AssignmentPending, AssignmentRunning)
		if err != nil {
			return err
		}
		for rows.Next() {
			var a openAssignment
			if err := rows.Scan(&a.id, &a.target, &a.objective); err != nil {
				rows.Close()
				return err
			}
			open = append(open, a)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, a := range open {
			if _, err := tx.ExecContext(ctx, `UPDATE timeline_assignments SET status=?, updated_at=? WHERE id=?`,
				AssignmentFailed, ts, a.id); err != nil {
				return err
			}
			cancelEvent := Event{
				ID: store.NewID("event"), RunID: runID, TS: ts, Actor: "human",
				Kind: EventAssignmentFailed, Target: a.target,
				Summary: "canceled: " + a.objective,
			}
			if err := appendEventTx(tx, &cancelEvent); err != nil {
				return err
			}
		}
		runEvent := Event{
			ID: store.NewID("event"), RunID: runID, TS: ts, Actor: "human",
			Kind: EventRunCanceled, Summary: "run canceled",
			Body: fmt.Sprintf("%d open assignment(s) failed", len(open)),
		}
		return appendEventTx(tx, &runEvent)
	})
	if err != nil {
		return 0, err
	}
	return len(open), nil
}

// ClaimAssignment atomically takes one pending assignment for a worker. A run
// whose goal was achieved concurrently is never handed new work: the goal check
// lives inside the same transaction as the claim, so a planner or worker that
// completes the goal cannot race a fresh claim into existence.
func (s *Store) ClaimAssignment(ctx context.Context, runID, worker string) (Assignment, bool, error) {
	runID = clean(runID)
	worker = clean(worker)
	if runID == "" || worker == "" {
		return Assignment{}, false, ErrInvalid
	}
	var claimed Assignment
	found := false
	cutoff := time.Now().Add(-DefaultAssignmentLease).UTC().Format(time.RFC3339Nano)
	err := s.st.WithTx(func(tx *sql.Tx) error {
		var goalStatus string
		goalErr := tx.QueryRowContext(ctx, `SELECT status FROM timeline_goals WHERE run_id=?`, runID).Scan(&goalStatus)
		if goalErr == nil && goalStatus == GoalAchieved {
			return nil
		}
		if goalErr != nil && !errors.Is(goalErr, sql.ErrNoRows) {
			return goalErr
		}
		row := tx.QueryRowContext(ctx, `SELECT id, run_id, target, objective, objective_kind, context, phase, role,
			from_findings, to_finding, status, worker, claimed_at, created_at, updated_at FROM timeline_assignments
			WHERE run_id=? AND (status=? OR (status=? AND claimed_at < ?))
			ORDER BY created_at, seq LIMIT 1`,
			runID, AssignmentPending, AssignmentRunning, cutoff)
		assignment, err := scanAssignment(row)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		ts := now()
		res, err := tx.ExecContext(ctx, `UPDATE timeline_assignments SET status=?, worker=?, claimed_at=?, updated_at=?
			WHERE id=? AND (status=? OR (status=? AND claimed_at < ?))`,
			AssignmentRunning, worker, ts, ts, assignment.ID, AssignmentPending, AssignmentRunning, cutoff)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrConflict
		}
		assignment.Status = AssignmentRunning
		assignment.Worker = worker
		assignment.ClaimedAt = ts
		assignment.UpdatedAt = ts
		claimed = assignment
		found = true
		event := Event{
			ID: store.NewID("event"), RunID: runID, TS: ts, Actor: worker,
			Kind: EventAssignment, Target: assignment.Target,
			Summary: "claimed: " + assignment.Objective,
		}
		return appendEventTx(tx, &event)
	})
	if err != nil {
		if errors.Is(err, ErrConflict) {
			return Assignment{}, false, nil
		}
		return Assignment{}, false, err
	}
	if !found {
		return Assignment{}, false, nil
	}
	return claimed, true, nil
}

// CompleteAssignment marks a running assignment done.
func (s *Store) CompleteAssignment(ctx context.Context, assignmentID, worker, summary string) error {
	return s.finishAssignment(ctx, assignmentID, worker, AssignmentDone, summary, EventAssignmentDone)
}

// FailAssignment marks a running assignment failed.
func (s *Store) FailAssignment(ctx context.Context, assignmentID, worker, reason string) error {
	return s.finishAssignment(ctx, assignmentID, worker, AssignmentFailed, reason, EventAssignmentFailed)
}

func (s *Store) finishAssignment(ctx context.Context, assignmentID, worker, status, summary, kind string) error {
	assignmentID = clean(assignmentID)
	worker = clean(worker)
	if assignmentID == "" || worker == "" {
		return ErrInvalid
	}
	return s.st.WithTx(func(tx *sql.Tx) error {
		var runID, target string
		if err := tx.QueryRowContext(ctx, `SELECT run_id, target FROM timeline_assignments
			WHERE id=? AND worker=? AND status=?`, assignmentID, worker, AssignmentRunning).Scan(&runID, &target); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrConflict
			}
			return err
		}
		ts := now()
		if _, err := tx.ExecContext(ctx, `UPDATE timeline_assignments SET status=?, updated_at=? WHERE id=?`,
			status, ts, assignmentID); err != nil {
			return err
		}
		event := Event{
			ID: store.NewID("event"), RunID: runID, TS: ts, Actor: worker,
			Kind: kind, Target: target, Summary: summary,
		}
		return appendEventTx(tx, &event)
	})
}

// CancelAssignment marks a pending or running assignment canceled after a
// planner control decision. It is a control event, not a failure or dead end.
func (s *Store) CancelAssignment(ctx context.Context, runID, assignmentID, reason string) error {
	runID = clean(runID)
	assignmentID = clean(assignmentID)
	if runID == "" || assignmentID == "" {
		return ErrInvalid
	}
	return s.st.WithTx(func(tx *sql.Tx) error {
		var target string
		err := tx.QueryRowContext(ctx, `SELECT target FROM timeline_assignments
			WHERE run_id=? AND id=? AND status IN (?,?)`,
			runID, assignmentID, AssignmentPending, AssignmentRunning).Scan(&target)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		ts := now()
		if _, err := tx.ExecContext(ctx, `UPDATE timeline_assignments SET status=?, updated_at=? WHERE run_id=? AND id=?`,
			AssignmentCanceled, ts, runID, assignmentID); err != nil {
			return err
		}
		event := Event{
			ID: store.NewID("event"), RunID: runID, TS: ts, Actor: "orchestrator",
			Kind: EventAssignmentCanceled, Target: target,
			Summary: "assignment canceled", Body: reason,
		}
		return appendEventTx(tx, &event)
	})
}

// AssignmentStatus returns the current status of one assignment. The worker
// registration path uses it to re-check a cancel that raced the claim->register
// window.
func (s *Store) AssignmentStatus(ctx context.Context, runID, assignmentID string) (string, error) {
	runID = clean(runID)
	assignmentID = clean(assignmentID)
	if runID == "" || assignmentID == "" {
		return "", ErrInvalid
	}
	var status string
	err := s.st.DB.QueryRowContext(ctx,
		`SELECT status FROM timeline_assignments WHERE run_id=? AND id=?`,
		runID, assignmentID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return status, nil
}

// Assignments lists assignments, optionally filtered by status.
func (s *Store) Assignments(ctx context.Context, runID, status string) ([]Assignment, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, ErrInvalid
	}
	query := `SELECT id, run_id, target, objective, objective_kind, context, phase, role, from_findings, to_finding,
		status, worker, claimed_at, created_at, updated_at
		FROM timeline_assignments WHERE run_id=?`
	args := []any{runID}
	if status != "" {
		query += " AND status=?"
		args = append(args, status)
	}
	query += " ORDER BY created_at, seq"
	rows, err := s.st.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Assignment{}
	for rows.Next() {
		var assignment Assignment
		var from string
		if err := rows.Scan(&assignment.ID, &assignment.RunID, &assignment.Target, &assignment.Objective,
			&assignment.ObjectiveKind, &assignment.Context, &assignment.Phase, &assignment.Role,
			&from, &assignment.ToFinding, &assignment.Status, &assignment.Worker, &assignment.ClaimedAt,
			&assignment.CreatedAt, &assignment.UpdatedAt); err != nil {
			return nil, err
		}
		assignment.FromFindings = parseIDs(from)
		out = append(out, assignment)
	}
	return out, rows.Err()
}

func scanAssignment(row *sql.Row) (Assignment, error) {
	var assignment Assignment
	var from string
	err := row.Scan(&assignment.ID, &assignment.RunID, &assignment.Target, &assignment.Objective,
		&assignment.ObjectiveKind, &assignment.Context, &assignment.Phase, &assignment.Role,
		&from, &assignment.ToFinding, &assignment.Status, &assignment.Worker, &assignment.ClaimedAt,
		&assignment.CreatedAt, &assignment.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Assignment{}, ErrNotFound
	}
	assignment.FromFindings = parseIDs(from)
	return assignment, err
}
