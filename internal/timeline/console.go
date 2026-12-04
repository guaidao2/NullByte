package timeline

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
)

// Console reads are deliberately bounded. The chronology page must not pull a
// whole timeline into memory: it asks for an overview, a frontier window, one
// record with its immediate neighbourhood, or a capped search result. These
// types are the persisted read model behind docs/CONSOLE_UI.md; none of them
// changes timeline semantics (no writes, no reordering, no derived events).

// ConsoleCounts is the small header aggregate of one run.
type ConsoleCounts struct {
	Events              int            `json:"events"`
	Evidence            int            `json:"evidence"`
	Findings            int            `json:"findings"`
	Assignments         int            `json:"assignments"`
	OpenAssignments     int            `json:"openAssignments"`
	FindingsByKind      map[string]int `json:"findingsByKind"`
	FindingsByStatus    map[string]int `json:"findingsByStatus"`
	AssignmentsByStatus map[string]int `json:"assignmentsByStatus"`
}

// ConsoleOverviewBounds records how much of the timeline the overview window
// actually contains, so the UI can say "已截断" instead of pretending the
// window is the whole history.
type ConsoleOverviewBounds struct {
	EventLimit      int  `json:"eventLimit"`
	EventsTruncated bool `json:"eventsTruncated"`
}

// ConsoleOverview is the top strip of the chronology: goal, aggregate counts,
// the assignments that are currently running, the latest goal_candidate, and a
// bounded tail of events.
type ConsoleOverview struct {
	Goal                Goal                  `json:"goal"`
	Counts              ConsoleCounts         `json:"counts"`
	ActiveAssignments   []Assignment          `json:"activeAssignments"`
	RecentGoalCandidate *Event                `json:"recentGoalCandidate,omitempty"`
	RecentEvents        []Event               `json:"recentEvents"`
	LatestEventSeq      int64                 `json:"latestEventSeq"`
	Bounds              ConsoleOverviewBounds `json:"bounds"`
}

// ConsoleFrontierCounts describes the totals behind the frontier window.
type ConsoleFrontierCounts struct {
	Assignments      int            `json:"assignments"`
	OpenAssignments  int            `json:"openAssignments"`
	Findings         int            `json:"findings"`
	FindingsByStatus map[string]int `json:"findingsByStatus"`
}

// ConsoleFrontierBounds records the per-list caps of the frontier response.
type ConsoleFrontierBounds struct {
	AssignmentLimit      int  `json:"assignmentLimit"`
	FindingLimit         int  `json:"findingLimit"`
	AssignmentsTruncated bool `json:"assignmentsTruncated"`
	FindingsTruncated    bool `json:"findingsTruncated"`
}

// ConsoleFrontier is the work queue plus recent findings. Open assignments are
// newest first; findings are newest first. The UI groups them by status.
type ConsoleFrontier struct {
	Assignments []Assignment          `json:"assignments"`
	Findings    []Finding             `json:"findings"`
	Counts      ConsoleFrontierCounts `json:"counts"`
	Bounds      ConsoleFrontierBounds `json:"bounds"`
}

// SearchQuery narrows a bounded console search.
type SearchQuery struct {
	// Text is matched case-insensitively against summary/body/target/actor/kind
	// for events and title/summary/detail/body/factKind/data/target/actor for
	// findings. Empty means "no text filter".
	Text   string
	Kind   string
	Actor  string
	Status string
	// Type is "event", "finding" or "all". Anything else is treated as "all".
	Type  string
	Limit int
}

// ConsoleSearchTotals reports exact match counts, not just the returned page.
type ConsoleSearchTotals struct {
	Events   int `json:"events"`
	Findings int `json:"findings"`
}

// ConsoleSearchItem is one hit. Exactly one payload field is set.
type ConsoleSearchItem struct {
	Type    string   `json:"type"`
	Event   *Event   `json:"event,omitempty"`
	Finding *Finding `json:"finding,omitempty"`
}

// ConsoleSearch is a capped, newest-first search result. Truncated is true when
// the total match count exceeds the returned items.
type ConsoleSearch struct {
	Items     []ConsoleSearchItem `json:"items"`
	Totals    ConsoleSearchTotals `json:"totals"`
	Returned  int                 `json:"returned"`
	Limit     int                 `json:"limit"`
	Truncated bool                `json:"truncated"`
}

// Console defaults/caps. They are exported so the HTTP layer and the docs share
// one source of truth instead of duplicating magic numbers.
const (
	DefaultOverviewEvents   = 60
	MaxOverviewEvents       = 200
	DefaultFrontierAssign   = 40
	MaxFrontierAssign       = 100
	DefaultFrontierFindings = 60
	MaxFrontierFindings     = 200
	DefaultSearchLimit      = 40
	MaxSearchLimit          = 100
	MaxDetailLinks          = 20
	// MaxActiveAssignments matches the scheduler's worker clamp (32), so the
	// overview never silently hides a running assignment.
	MaxActiveAssignments = 32
)

// ClampOverviewEvents bounds the requested event tail.
func ClampOverviewEvents(n int) int {
	if n <= 0 {
		return DefaultOverviewEvents
	}
	if n > MaxOverviewEvents {
		return MaxOverviewEvents
	}
	return n
}

// ClampFrontierAssignments bounds the requested assignment window.
func ClampFrontierAssignments(n int) int {
	if n <= 0 {
		return DefaultFrontierAssign
	}
	if n > MaxFrontierAssign {
		return MaxFrontierAssign
	}
	return n
}

// ClampFrontierFindings bounds the requested finding window.
func ClampFrontierFindings(n int) int {
	if n <= 0 {
		return DefaultFrontierFindings
	}
	if n > MaxFrontierFindings {
		return MaxFrontierFindings
	}
	return n
}

// ClampSearchLimit bounds one search page.
func ClampSearchLimit(n int) int {
	if n <= 0 {
		return DefaultSearchLimit
	}
	if n > MaxSearchLimit {
		return MaxSearchLimit
	}
	return n
}

func emptyCounts() map[string]int { return map[string]int{} }

// Overview assembles the bounded top strip. The caller supplies the goal (the
// HTTP layer may synthesize the read-only fallback for a run whose goal has not
// been seeded yet), so this method stays a pure read.
func (s *Store) Overview(ctx context.Context, runID string, goal Goal, eventLimit int) (ConsoleOverview, error) {
	runID = clean(runID)
	if runID == "" {
		return ConsoleOverview{}, ErrInvalid
	}
	eventLimit = ClampOverviewEvents(eventLimit)
	overview := ConsoleOverview{
		Goal: goal,
		Counts: ConsoleCounts{
			FindingsByKind:      emptyCounts(),
			FindingsByStatus:    emptyCounts(),
			AssignmentsByStatus: emptyCounts(),
		},
		ActiveAssignments: []Assignment{},
		RecentEvents:      []Event{},
		Bounds:            ConsoleOverviewBounds{EventLimit: eventLimit},
	}
	if err := s.st.DB.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(CASE WHEN kind=? THEN 1 ELSE 0 END),0), COALESCE(MAX(seq),0)
		 FROM timeline_events WHERE run_id=?`, EventEvidence, runID).
		Scan(&overview.Counts.Events, &overview.Counts.Evidence, &overview.LatestEventSeq); err != nil {
		return ConsoleOverview{}, err
	}
	findings, err := s.countByColumn(ctx, "timeline_findings", "kind", runID)
	if err != nil {
		return ConsoleOverview{}, err
	}
	overview.Counts.FindingsByKind = findings
	for _, count := range findings {
		overview.Counts.Findings += count
	}
	statuses, err := s.countByColumn(ctx, "timeline_findings", "status", runID)
	if err != nil {
		return ConsoleOverview{}, err
	}
	overview.Counts.FindingsByStatus = statuses
	assignmentStatuses, err := s.countByColumn(ctx, "timeline_assignments", "status", runID)
	if err != nil {
		return ConsoleOverview{}, err
	}
	overview.Counts.AssignmentsByStatus = assignmentStatuses
	for _, count := range assignmentStatuses {
		overview.Counts.Assignments += count
	}
	overview.Counts.OpenAssignments = assignmentStatuses[AssignmentPending] + assignmentStatuses[AssignmentRunning]

	active, err := s.assignmentsWhere(ctx, runID,
		`status=? ORDER BY COALESCE(claimed_at, created_at) DESC, seq DESC LIMIT ?`,
		AssignmentRunning, MaxActiveAssignments)
	if err != nil {
		return ConsoleOverview{}, err
	}
	overview.ActiveAssignments = active

	events, err := s.List(ctx, runID, Filter{Limit: eventLimit})
	if err != nil {
		return ConsoleOverview{}, err
	}
	overview.RecentEvents = events
	overview.Bounds.EventsTruncated = overview.Counts.Events > len(events)

	if candidate, err := s.LatestGoalCandidate(ctx, runID); err == nil {
		overview.RecentGoalCandidate = &candidate
	} else if !errors.Is(err, ErrNotFound) {
		return ConsoleOverview{}, err
	}
	return overview, nil
}

// Frontier returns the pending/running queue and the newest findings, both
// capped. Open assignments are what the commander can still steer; recent
// findings are the newest facts to inspect.
func (s *Store) Frontier(ctx context.Context, runID string, assignmentLimit, findingLimit int) (ConsoleFrontier, error) {
	runID = clean(runID)
	if runID == "" {
		return ConsoleFrontier{}, ErrInvalid
	}
	assignmentLimit = ClampFrontierAssignments(assignmentLimit)
	findingLimit = ClampFrontierFindings(findingLimit)
	frontier := ConsoleFrontier{
		Assignments: []Assignment{},
		Findings:    []Finding{},
		Counts:      ConsoleFrontierCounts{FindingsByStatus: emptyCounts()},
		Bounds: ConsoleFrontierBounds{
			AssignmentLimit: assignmentLimit, FindingLimit: findingLimit,
		},
	}
	statuses, err := s.countByColumn(ctx, "timeline_assignments", "status", runID)
	if err != nil {
		return ConsoleFrontier{}, err
	}
	frontier.Counts.Assignments = 0
	for _, count := range statuses {
		frontier.Counts.Assignments += count
	}
	frontier.Counts.OpenAssignments = statuses[AssignmentPending] + statuses[AssignmentRunning]

	open, err := s.assignmentsWhere(ctx, runID,
		`status IN (?,?) ORDER BY created_at DESC, seq DESC LIMIT ?`,
		AssignmentPending, AssignmentRunning, assignmentLimit)
	if err != nil {
		return ConsoleFrontier{}, err
	}
	frontier.Assignments = open
	frontier.Bounds.AssignmentsTruncated = frontier.Counts.OpenAssignments > len(open)

	findingStatuses, err := s.countByColumn(ctx, "timeline_findings", "status", runID)
	if err != nil {
		return ConsoleFrontier{}, err
	}
	frontier.Counts.FindingsByStatus = findingStatuses
	for _, count := range findingStatuses {
		frontier.Counts.Findings += count
	}
	recent, err := s.findingsWhere(ctx, runID,
		`ORDER BY ts DESC, seq DESC LIMIT ?`, findingLimit)
	if err != nil {
		return ConsoleFrontier{}, err
	}
	frontier.Findings = recent
	frontier.Bounds.FindingsTruncated = frontier.Counts.Findings > len(recent)
	return frontier, nil
}

// SearchTimeline performs one bounded search over events and/or findings. It
// returns exact match totals so the UI can report truncation honestly.
func (s *Store) SearchTimeline(ctx context.Context, runID string, q SearchQuery) (ConsoleSearch, error) {
	runID = clean(runID)
	if runID == "" {
		return ConsoleSearch{}, ErrInvalid
	}
	q.Limit = ClampSearchLimit(q.Limit)
	kind := strings.ToLower(strings.TrimSpace(q.Type))
	searchEvents := kind == "" || kind == "all" || kind == "event"
	searchFindings := kind == "" || kind == "all" || kind == "finding"
	if !searchEvents && !searchFindings {
		searchEvents, searchFindings = true, true
	}

	eventWhere, eventArgs := searchEventWhere(runID, q)
	findingWhere, findingArgs := searchFindingWhere(runID, q)
	result := ConsoleSearch{Items: []ConsoleSearchItem{}, Limit: q.Limit}

	if searchEvents {
		if err := s.st.DB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM timeline_events WHERE `+eventWhere, eventArgs...).
			Scan(&result.Totals.Events); err != nil {
			return ConsoleSearch{}, err
		}
		if result.Totals.Events > 0 {
			queryArgs := append(append([]any{}, eventArgs...), q.Limit)
			rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, ts, seq, actor, kind, target, summary, body,
				evidence_ids, finding_id, assignment_id, hash, prev_hash FROM timeline_events WHERE `+eventWhere+
				` ORDER BY seq DESC LIMIT ?`, queryArgs...)
			if err != nil {
				return ConsoleSearch{}, err
			}
			eventItems := []Event{}
			for rows.Next() {
				event, err := scanEventRow(rows)
				if err != nil {
					rows.Close()
					return ConsoleSearch{}, err
				}
				eventItems = append(eventItems, event)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return ConsoleSearch{}, err
			}
			rows.Close()
			if err := s.stampEventVerification(ctx, runID, eventItems); err != nil {
				return ConsoleSearch{}, err
			}
			for i := range eventItems {
				result.Items = append(result.Items, ConsoleSearchItem{Type: "event", Event: &eventItems[i]})
			}
		}
	}

	if searchFindings {
		if err := s.st.DB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM timeline_findings WHERE `+findingWhere, findingArgs...).
			Scan(&result.Totals.Findings); err != nil {
			return ConsoleSearch{}, err
		}
		if result.Totals.Findings > 0 {
			queryArgs := append(append([]any{}, findingArgs...), q.Limit)
			rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, ts, actor, kind, title, summary, detail,
				fact_kind, data, source_assignment_id, target, body, evidence_ids, status
				FROM timeline_findings WHERE `+findingWhere+` ORDER BY seq DESC LIMIT ?`, queryArgs...)
			if err != nil {
				return ConsoleSearch{}, err
			}
			findingItems := []Finding{}
			for rows.Next() {
				finding, err := scanFindingRow(rows)
				if err != nil {
					rows.Close()
					return ConsoleSearch{}, err
				}
				findingItems = append(findingItems, finding)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return ConsoleSearch{}, err
			}
			rows.Close()
			if err := s.stampFindingsVerification(ctx, runID, findingItems); err != nil {
				return ConsoleSearch{}, err
			}
			for i := range findingItems {
				findingCopy := findingItems[i]
				result.Items = append(result.Items, ConsoleSearchItem{Type: "finding", Finding: &findingCopy})
			}
		}
	}

	sortSearchItems(result.Items)
	if len(result.Items) > q.Limit {
		result.Items = result.Items[:q.Limit]
	}
	result.Returned = len(result.Items)
	result.Truncated = result.Totals.Events+result.Totals.Findings > result.Returned
	return result, nil
}

func searchEventWhere(runID string, q SearchQuery) (string, []any) {
	where := `run_id=?`
	args := []any{runID}
	if text := clean(q.Text); text != "" {
		pattern := likePattern(text)
		where += ` AND (summary LIKE ? ESCAPE '\' OR body LIKE ? ESCAPE '\' OR target LIKE ? ESCAPE '\' OR actor LIKE ? ESCAPE '\' OR kind LIKE ? ESCAPE '\')`
		args = append(args, pattern, pattern, pattern, pattern, pattern)
	}
	if kind := clean(q.Kind); kind != "" {
		where += ` AND kind=?`
		args = append(args, kind)
	}
	if actor := clean(q.Actor); actor != "" {
		where += ` AND actor=?`
		args = append(args, actor)
	}
	return where, args
}

func searchFindingWhere(runID string, q SearchQuery) (string, []any) {
	where := `run_id=?`
	args := []any{runID}
	if text := clean(q.Text); text != "" {
		pattern := likePattern(text)
		where += " AND (title LIKE ? ESCAPE '\\' OR summary LIKE ? ESCAPE '\\' OR detail LIKE ? ESCAPE '\\' OR body LIKE ? ESCAPE '\\'" +
			" OR fact_kind LIKE ? ESCAPE '\\' OR data LIKE ? ESCAPE '\\' OR target LIKE ? ESCAPE '\\' OR actor LIKE ? ESCAPE '\\' OR kind LIKE ? ESCAPE '\\')"
		args = append(args, pattern, pattern, pattern, pattern, pattern, pattern, pattern, pattern, pattern)
	}
	if kind := clean(q.Kind); kind != "" {
		where += ` AND kind=?`
		args = append(args, kind)
	}
	if actor := clean(q.Actor); actor != "" {
		where += ` AND actor=?`
		args = append(args, actor)
	}
	if status := clean(q.Status); status != "" {
		where += ` AND status=?`
		args = append(args, status)
	}
	return where, args
}

func likePattern(text string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + replacer.Replace(text) + "%"
}

func (s *Store) countByColumn(ctx context.Context, table, column, runID string) (map[string]int, error) {
	// The table/column names are package constants, never user input.
	rows, err := s.st.DB.QueryContext(ctx,
		`SELECT `+column+`, COUNT(*) FROM `+table+` WHERE run_id=? GROUP BY `+column, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := emptyCounts()
	for rows.Next() {
		var key string
		var count int
		if err := rows.Scan(&key, &count); err != nil {
			return nil, err
		}
		counts[key] = count
	}
	return counts, rows.Err()
}

func (s *Store) assignmentsWhere(ctx context.Context, runID, tail string, args ...any) ([]Assignment, error) {
	query := `SELECT id, run_id, target, objective, context, phase, role, from_findings, to_finding,
		status, worker, claimed_at, created_at, updated_at
		FROM timeline_assignments WHERE run_id=? AND ` + tail
	queryArgs := append([]any{runID}, args...)
	rows, err := s.st.DB.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Assignment{}
	for rows.Next() {
		assignment, err := scanAssignmentRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, assignment)
	}
	return out, rows.Err()
}

func (s *Store) findingsWhere(ctx context.Context, runID, tail string, args ...any) ([]Finding, error) {
	query := `SELECT id, run_id, ts, actor, kind, title, summary, detail, fact_kind, data,
		source_assignment_id, target, body, evidence_ids, status
		FROM timeline_findings WHERE run_id=? ` + tail
	queryArgs := append([]any{runID}, args...)
	rows, err := s.st.DB.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Finding{}
	for rows.Next() {
		finding, err := scanFindingRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, finding)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.stampFindingsVerification(ctx, clean(runID), out); err != nil {
		return nil, err
	}
	return out, nil
}

// EventByID reads one event belonging to the run.
func (s *Store) EventByID(ctx context.Context, runID, id string) (Event, error) {
	var event Event
	var evidence string
	err := s.st.DB.QueryRowContext(ctx, `SELECT id, run_id, ts, seq, actor, kind, target, summary, body,
		evidence_ids, finding_id, assignment_id, hash, prev_hash FROM timeline_events WHERE run_id=? AND id=?`,
		clean(runID), clean(id)).Scan(&event.ID, &event.RunID, &event.TS, &event.Seq, &event.Actor,
		&event.Kind, &event.Target, &event.Summary, &event.Body, &evidence, &event.FindingID,
		&event.AssignmentID, &event.Hash, &event.PrevHash)
	if errors.Is(err, sql.ErrNoRows) {
		return Event{}, ErrNotFound
	}
	if err != nil {
		return Event{}, err
	}
	event.EvidenceIDs = parseIDs(evidence)
	events := []Event{event}
	if err := s.stampEventVerification(ctx, clean(runID), events); err != nil {
		return Event{}, err
	}
	return events[0], nil
}

// FindingByID reads one finding belonging to the run.
func (s *Store) FindingByID(ctx context.Context, runID, id string) (Finding, error) {
	var finding Finding
	var evidence, data string
	err := s.st.DB.QueryRowContext(ctx, `SELECT id, run_id, ts, actor, kind, title, summary, detail,
		fact_kind, data, source_assignment_id, target, body, evidence_ids, status
		FROM timeline_findings WHERE run_id=? AND id=?`, clean(runID), clean(id)).Scan(
		&finding.ID, &finding.RunID, &finding.TS, &finding.Actor, &finding.Kind, &finding.Title,
		&finding.Summary, &finding.Detail, &finding.FactKind, &data, &finding.SourceAssignmentID,
		&finding.Target, &finding.Body, &evidence, &finding.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return Finding{}, ErrNotFound
	}
	if err != nil {
		return Finding{}, err
	}
	finding.Data = parseMap(data)
	finding.EvidenceIDs = parseIDs(evidence)
	stamped := []Finding{finding}
	if err := s.stampFindingsVerification(ctx, clean(runID), stamped); err != nil {
		return Finding{}, err
	}
	return stamped[0], nil
}

// AssignmentByID reads one assignment belonging to the run.
func (s *Store) AssignmentByID(ctx context.Context, runID, id string) (Assignment, error) {
	var assignment Assignment
	var from string
	err := s.st.DB.QueryRowContext(ctx, `SELECT id, run_id, target, objective, context, phase, role,
		from_findings, to_finding, status, worker, claimed_at, created_at, updated_at
		FROM timeline_assignments WHERE run_id=? AND id=?`, clean(runID), clean(id)).Scan(
		&assignment.ID, &assignment.RunID, &assignment.Target, &assignment.Objective,
		&assignment.Context, &assignment.Phase, &assignment.Role, &from, &assignment.ToFinding,
		&assignment.Status, &assignment.Worker, &assignment.ClaimedAt,
		&assignment.CreatedAt, &assignment.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Assignment{}, ErrNotFound
	}
	if err != nil {
		return Assignment{}, err
	}
	assignment.FromFindings = parseIDs(from)
	return assignment, nil
}

// EventsByIDs resolves a bounded list of event ids, newest-window first by seq.
// Ids that do not exist are silently skipped; the caller can compare counts.
func (s *Store) EventsByIDs(ctx context.Context, runID string, ids []string, limit int) ([]Event, error) {
	cleaned := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = clean(id); id != "" {
			cleaned = append(cleaned, id)
		}
	}
	if len(cleaned) == 0 {
		return []Event{}, nil
	}
	if limit <= 0 || limit > MaxDetailLinks {
		limit = MaxDetailLinks
	}
	placeholders := make([]string, 0, len(cleaned))
	args := make([]any, 0, len(cleaned)+2)
	args = append(args, clean(runID))
	for _, id := range cleaned {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	args = append(args, limit)
	rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, ts, seq, actor, kind, target, summary, body,
		evidence_ids, finding_id, assignment_id, hash, prev_hash FROM timeline_events
		WHERE run_id=? AND id IN (`+strings.Join(placeholders, ",")+`) ORDER BY seq ASC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		event, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.stampEventVerification(ctx, clean(runID), out); err != nil {
		return nil, err
	}
	return out, nil
}

// EventsReferencingEvidence returns the bounded set of events whose evidenceIds
// include eventID. That is the reverse edge a "what used this evidence" view
// needs without scanning the whole timeline client side.
func (s *Store) EventsReferencingEvidence(ctx context.Context, runID, eventID string, limit int) ([]Event, error) {
	eventID = clean(eventID)
	if eventID == "" {
		return []Event{}, nil
	}
	if limit <= 0 || limit > MaxDetailLinks {
		limit = MaxDetailLinks
	}
	rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, ts, seq, actor, kind, target, summary, body,
		evidence_ids, finding_id, assignment_id, hash, prev_hash FROM timeline_events
		WHERE run_id=? AND evidence_ids LIKE ? ESCAPE '\' ORDER BY seq DESC LIMIT ?`,
		clean(runID), likeContains(eventID), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		event, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.stampEventVerification(ctx, clean(runID), out); err != nil {
		return nil, err
	}
	return out, nil
}

// AssignmentsUsingFinding returns every assignment that declares findingID as a
// prerequisite. Assignments are few per run, but the result is still capped by
// MaxDetailLinks on the server side.
func (s *Store) AssignmentsUsingFinding(ctx context.Context, runID, findingID string) ([]Assignment, error) {
	findingID = clean(findingID)
	if findingID == "" {
		return []Assignment{}, nil
	}
	return s.assignmentsWhere(ctx, runID,
		`from_findings LIKE ? ESCAPE '\' ORDER BY created_at ASC, seq ASC LIMIT ?`,
		likeContains(findingID), MaxDetailLinks)
}

// EventsForAssignment returns the bounded set of main-timeline events that can
// be attributed to one assignment without inventing a new column: the lifecycle
// events written with the assignment's target, plus finding events for facts
// whose source_assignment_id is this assignment. Newest last.
func (s *Store) EventsForAssignment(ctx context.Context, runID, assignmentID string, limit int) ([]Event, error) {
	assignment, err := s.AssignmentByID(ctx, runID, assignmentID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > MaxDetailLinks {
		limit = MaxDetailLinks
	}
	where := `run_id=? AND finding_id IN (
		SELECT id FROM timeline_findings WHERE run_id=? AND source_assignment_id=?)`
	args := []any{clean(runID), clean(runID), clean(assignmentID)}
	if target := clean(assignment.Target); target != "" {
		where += ` OR (run_id=? AND target=? AND kind IN (?,?,?,?))`
		args = append(args, clean(runID), target,
			EventAssignment, EventAssignmentDone, EventAssignmentFailed, EventAssignmentConcluded)
	}
	args = append(args, limit)
	rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, ts, seq, actor, kind, target, summary, body,
		evidence_ids, finding_id, assignment_id, hash, prev_hash FROM timeline_events WHERE `+where+`
		ORDER BY seq DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		event, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.stampEventVerification(ctx, clean(runID), out); err != nil {
		return nil, err
	}
	for left, right := 0, len(out)-1; left < right; left, right = left+1, right-1 {
		out[left], out[right] = out[right], out[left]
	}
	return out, nil
}

// FindingsByIDs resolves a bounded list of finding ids in the order given.
// Missing ids are skipped.
func (s *Store) FindingsByIDs(ctx context.Context, runID string, ids []string, limit int) ([]Finding, error) {
	cleaned := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = clean(id); id != "" {
			cleaned = append(cleaned, id)
		}
	}
	if len(cleaned) == 0 {
		return []Finding{}, nil
	}
	if limit <= 0 || limit > MaxDetailLinks {
		limit = MaxDetailLinks
	}
	placeholders := make([]string, 0, len(cleaned))
	args := make([]any, 0, len(cleaned)+2)
	args = append(args, clean(runID))
	for _, id := range cleaned {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	args = append(args, limit)
	rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, ts, actor, kind, title, summary, detail,
		fact_kind, data, source_assignment_id, target, body, evidence_ids, status
		FROM timeline_findings WHERE run_id=? AND id IN (`+strings.Join(placeholders, ",")+`)
		ORDER BY seq ASC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := map[string]Finding{}
	for rows.Next() {
		finding, err := scanFindingRow(rows)
		if err != nil {
			return nil, err
		}
		found[finding.ID] = finding
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Finding, 0, len(found))
	for _, id := range cleaned {
		if finding, ok := found[id]; ok {
			out = append(out, finding)
		}
	}
	if err := s.stampFindingsVerification(ctx, clean(runID), out); err != nil {
		return nil, err
	}
	return out, nil
}

// EventsForFinding returns the bounded set of events written for one finding
// (the provenance edges). Newest last, matching the timeline order.
func (s *Store) EventsForFinding(ctx context.Context, runID, findingID string, limit int) ([]Event, error) {
	findingID = clean(findingID)
	if findingID == "" {
		return []Event{}, nil
	}
	if limit <= 0 || limit > MaxDetailLinks {
		limit = MaxDetailLinks
	}
	rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, ts, seq, actor, kind, target, summary, body,
		evidence_ids, finding_id, assignment_id, hash, prev_hash FROM timeline_events
		WHERE run_id=? AND finding_id=? ORDER BY seq ASC LIMIT ?`,
		clean(runID), findingID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		event, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.stampEventVerification(ctx, clean(runID), out); err != nil {
		return nil, err
	}
	return out, nil
}

// likeContains wraps an exact value for a `LIKE ? ESCAPE '\'` substring match.
// Callers only use it for ids, so no user text needs escaping here; the
// replacer is still applied to stay safe if that ever changes.
func likeContains(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%\"" + replacer.Replace(value) + "\"%"
}

func scanEventRow(rows *sql.Rows) (Event, error) {
	var event Event
	var evidence string
	err := rows.Scan(&event.ID, &event.RunID, &event.TS, &event.Seq, &event.Actor, &event.Kind,
		&event.Target, &event.Summary, &event.Body, &evidence, &event.FindingID, &event.AssignmentID,
		&event.Hash, &event.PrevHash)
	if err != nil {
		return Event{}, err
	}
	event.EvidenceIDs = parseIDs(evidence)
	return event, nil
}

func scanFindingRow(rows *sql.Rows) (Finding, error) {
	var finding Finding
	var evidence, data string
	if err := rows.Scan(&finding.ID, &finding.RunID, &finding.TS, &finding.Actor, &finding.Kind,
		&finding.Title, &finding.Summary, &finding.Detail, &finding.FactKind, &data,
		&finding.SourceAssignmentID, &finding.Target, &finding.Body, &evidence, &finding.Status); err != nil {
		return Finding{}, err
	}
	finding.Data = parseMap(data)
	finding.EvidenceIDs = parseIDs(evidence)
	return finding, nil
}

func scanAssignmentRow(rows *sql.Rows) (Assignment, error) {
	var assignment Assignment
	var from string
	if err := rows.Scan(&assignment.ID, &assignment.RunID, &assignment.Target, &assignment.Objective,
		&assignment.Context, &assignment.Phase, &assignment.Role, &from, &assignment.ToFinding,
		&assignment.Status, &assignment.Worker, &assignment.ClaimedAt,
		&assignment.CreatedAt, &assignment.UpdatedAt); err != nil {
		return Assignment{}, err
	}
	assignment.FromFindings = parseIDs(from)
	return assignment, nil
}

// sortSearchItems orders merged events/findings newest first. Timestamps are
// RFC3339Nano strings; parsing keeps the order stable even when fraction
// lengths differ.
func sortSearchItems(items []ConsoleSearchItem) {
	sort.SliceStable(items, func(i, j int) bool {
		left, right := searchItemTime(items[i]), searchItemTime(items[j])
		if left.IsZero() || right.IsZero() {
			return searchItemTimeString(items[i]) > searchItemTimeString(items[j])
		}
		return left.After(right)
	})
}

func searchItemTime(item ConsoleSearchItem) time.Time {
	value := searchItemTimeString(item)
	if value == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

func searchItemTimeString(item ConsoleSearchItem) string {
	if item.Event != nil {
		return item.Event.TS
	}
	if item.Finding != nil {
		return item.Finding.TS
	}
	return ""
}
