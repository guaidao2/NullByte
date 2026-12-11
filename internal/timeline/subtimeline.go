package timeline

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/guaidao2/nullbyte/internal/store"
)

// SubEvent is one lightweight tool-call record on an assignment's console. It
// is deliberately not a timeline event: the planner and commander never read it
// by default. The UI worker panel and the on-demand read_subtimeline tool are
// its only consumers.
type SubEvent struct {
	ID            string `json:"id"`
	RunID         string `json:"runId"`
	AssignmentID  string `json:"assignmentId"`
	TS            string `json:"ts"`
	Tool          string `json:"tool"`
	ArgsSummary   string `json:"argsSummary,omitempty"`
	ResultSummary string `json:"resultSummary,omitempty"`
	ExitCode      int    `json:"exitCode,omitempty"`
	HasExit       bool   `json:"hasExit,omitempty"`
	StdoutBytes   int64  `json:"stdoutBytes,omitempty"`
	StderrBytes   int64  `json:"stderrBytes,omitempty"`
	DurationMS    int64  `json:"durationMs,omitempty"`
	RawSHA256     string `json:"rawSha256,omitempty"`
	Error         string `json:"error,omitempty"`
	// Private marks a row that is retained for audit but excluded from every
	// shared read (console, read_subtimeline and the conclude digest). New
	// private observations are never persisted; the flag also covers legacy
	// `read_private_evidence` rows written before the persistence boundary
	// dropped them.
	Private bool `json:"private,omitempty"`
}

// DefaultSubEventRetention is how many tool events one assignment keeps. The
// oldest rows are pruned on write so a long tool loop cannot grow without
// bound; the retention is a console cap, not an execution cap.
const DefaultSubEventRetention = 200

// Conclude observation digest limits. A tool-less conclusion is a new child
// with no transcript, so the dispatcher hands it the tail of the assignment's
// subtimeline. These are prompt-size caps, not retention caps: the full
// console stays readable through the UI and read_subtimeline during a run.
const (
	// MaxConcludeObservations is how many recent tool calls one conclusion sees.
	MaxConcludeObservations = 40
	// MaxConcludeObservationChars bounds the rendered observation text. The
	// budget is counted in Unicode code points on the final rendered form,
	// including the "- " prefix and the separating newline, so a CJK digest is
	// not cut short by byte length and the prompt never exceeds the cap.
	MaxConcludeObservationChars = 12000
)

// subEventObservationLine renders one tool call as a single prompt line: tool,
// argument summary, result summary and exit status. Args/result were already
// clipped and redacted when the row was persisted, so this adds no new raw data.
func subEventObservationLine(event SubEvent) string {
	// Defense in depth: the store read already filters private rows, but a
	// direct caller must never render a recipient-only observation either.
	if event.Private {
		return ""
	}
	var b strings.Builder
	b.WriteString("[")
	b.WriteString(event.Tool)
	b.WriteString("]")
	if args := strings.TrimSpace(event.ArgsSummary); args != "" {
		b.WriteString(" args=")
		b.WriteString(args)
	}
	if result := strings.TrimSpace(event.ResultSummary); result != "" {
		b.WriteString(" -> ")
		b.WriteString(result)
	}
	if event.HasExit {
		fmt.Fprintf(&b, " (exit=%d)", event.ExitCode)
	}
	if errText := strings.TrimSpace(event.Error); errText != "" {
		b.WriteString(" error=")
		b.WriteString(errText)
	}
	return b.String()
}

// observationLineCost is the exact prompt cost of one rendered observation:
// the "- " prefix, the text itself (counted as runes, not bytes) and the
// newline that joins it to the next line.
func observationLineCost(line string) int {
	return len("- ") + utf8.RuneCountInString(line) + len("\n")
}

// boundedObservationLines keeps the newest lines that fit the rendered
// observation budget. Input is chronological; output is chronological too. A
// single line that cannot fit on its own is skipped instead of clearing the
// whole digest, and once an older line no longer fits the remaining budget the
// walk stops (all earlier lines are even older).
func boundedObservationLines(lines []string) []string {
	kept := make([]string, 0, len(lines))
	used := 0
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		cost := observationLineCost(line)
		if cost > MaxConcludeObservationChars {
			continue
		}
		if used+cost > MaxConcludeObservationChars {
			break
		}
		used += cost
		kept = append(kept, line)
	}
	for left, right := 0, len(kept)-1; left < right; left, right = left+1, right-1 {
		kept[left], kept[right] = kept[right], kept[left]
	}
	return kept
}

// concludeObservationLines turns a chronological subtimeline tail into bounded
// prompt lines. The newest observations win when the rendered character budget
// closes, then the kept lines are returned oldest to newest.
func concludeObservationLines(events []SubEvent) []string {
	if len(events) == 0 {
		return nil
	}
	if len(events) > MaxConcludeObservations {
		events = events[len(events)-MaxConcludeObservations:]
	}
	lines := make([]string, 0, len(events))
	for _, event := range events {
		if line := subEventObservationLine(event); line != "" {
			lines = append(lines, line)
		}
	}
	return boundedObservationLines(lines)
}

// ToolEvent is what a worker reports after one tool call. The worker process
// serializes it to a side channel; the dispatcher persists it as a SubEvent.
type ToolEvent struct {
	RunID        string `json:"runId,omitempty"`
	AssignmentID string `json:"assignmentId,omitempty"`
	Tool         string `json:"tool"`
	// Private marks a tool result that is scoped to this worker (private team
	// evidence). A private event is never persisted to the shared subtimeline.
	Private       bool   `json:"private,omitempty"`
	ArgsSummary   string `json:"argsSummary,omitempty"`
	ResultSummary string `json:"resultSummary,omitempty"`
	ExitCode      int    `json:"exitCode,omitempty"`
	HasExit       bool   `json:"hasExit,omitempty"`
	StdoutBytes   int64  `json:"stdoutBytes,omitempty"`
	StderrBytes   int64  `json:"stderrBytes,omitempty"`
	DurationMS    int64  `json:"durationMs,omitempty"`
	RawSHA256     string `json:"rawSha256,omitempty"`
	Error         string `json:"error,omitempty"`
}

// AppendSubEvent persists one tool event and applies per-assignment retention.
// It returns ErrInvalid for an event without a run or assignment id.
func (s *Store) AppendSubEvent(ctx context.Context, event SubEvent) (SubEvent, error) {
	event.RunID = clean(event.RunID)
	event.AssignmentID = clean(event.AssignmentID)
	if event.RunID == "" || event.AssignmentID == "" {
		return SubEvent{}, ErrInvalid
	}
	if event.ID == "" {
		event.ID = store.NewID("sub")
	}
	if event.TS == "" {
		event.TS = now()
	}
	event.Tool = clean(event.Tool)
	err := s.st.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO timeline_sub_events
			(id, run_id, assignment_id, ts, tool, args_summary, result_summary,
			 exit_code, has_exit, stdout_bytes, stderr_bytes, duration_ms, raw_sha256, error, private)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			event.ID, event.RunID, event.AssignmentID, event.TS, event.Tool,
			event.ArgsSummary, event.ResultSummary, event.ExitCode, boolInt(event.HasExit),
			event.StdoutBytes, event.StderrBytes, event.DurationMS, event.RawSHA256, event.Error,
			boolInt(event.Private)); err != nil {
			return err
		}
		if s.subEventRetention > 0 {
			return pruneSubEventsTx(tx, event.RunID, event.AssignmentID, s.subEventRetention)
		}
		return nil
	})
	if err != nil {
		return SubEvent{}, err
	}
	return event, nil
}

// pruneSubEventsTx deletes the oldest rows beyond keep for one assignment.
func pruneSubEventsTx(tx *sql.Tx, runID, assignmentID string, keep int) error {
	if keep <= 0 {
		return nil
	}
	_, err := tx.Exec(`DELETE FROM timeline_sub_events
		WHERE run_id=? AND assignment_id=? AND seq NOT IN (
			SELECT seq FROM timeline_sub_events
			WHERE run_id=? AND assignment_id=? ORDER BY seq DESC LIMIT ?
		)`, runID, assignmentID, runID, assignmentID, keep)
	return err
}

// SubEvents returns one assignment's most recent non-private tool events in
// chronological order. A non-positive limit means all retained rows.
// Rows marked private (including legacy read_private_evidence rows backfilled
// by the upgrade migration) are excluded from every shared read.
func (s *Store) SubEvents(ctx context.Context, runID, assignmentID string, limit int) ([]SubEvent, error) {
	runID = clean(runID)
	assignmentID = clean(assignmentID)
	if runID == "" || assignmentID == "" {
		return nil, ErrInvalid
	}
	query := `SELECT id, run_id, assignment_id, ts, tool,
		args_summary, result_summary, exit_code, has_exit, stdout_bytes, stderr_bytes,
		duration_ms, raw_sha256, error, private
		FROM timeline_sub_events WHERE run_id=? AND assignment_id=? AND private=0
		ORDER BY seq DESC`
	args := []any{runID, assignmentID}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.st.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []SubEvent{}
	for rows.Next() {
		var event SubEvent
		var hasExit, private int
		if err := rows.Scan(&event.ID, &event.RunID, &event.AssignmentID, &event.TS, &event.Tool,
			&event.ArgsSummary, &event.ResultSummary, &event.ExitCode, &hasExit,
			&event.StdoutBytes, &event.StderrBytes, &event.DurationMS, &event.RawSHA256, &event.Error,
			&private); err != nil {
			return nil, err
		}
		event.HasExit = hasExit != 0
		event.Private = private != 0
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for left, right := 0, len(events)-1; left < right; left, right = left+1, right-1 {
		events[left], events[right] = events[right], events[left]
	}
	return events, nil
}

// SubEventCount reports how many retained, non-private tool events one
// assignment has. Console totals use the same filter as SubEvents, so a legacy
// private row can no longer make total > returned look like a false truncation.
func (s *Store) SubEventCount(ctx context.Context, runID, assignmentID string) (int, error) {
	var count int
	err := s.st.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM timeline_sub_events WHERE run_id=? AND assignment_id=? AND private=0`,
		clean(runID), clean(assignmentID)).Scan(&count)
	return count, err
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// subEventFromToolEvent maps a worker observation to the persisted form. The
// persistence boundary redacts the operator's own configured secrets and clips
// again, so a producer that forgot to sanitize cannot leak a provider key into
// the console. It never hides target loot (JWT/cookie/admin token): those stay
// visible for analysis. A private observation maps to the zero event, which the
// caller must treat as "do not persist".
func subEventFromToolEvent(runID string, event ToolEvent, redactor SecretRedactor) SubEvent {
	if event.Private {
		return SubEvent{}
	}
	return SubEvent{
		RunID: runID, AssignmentID: event.AssignmentID, TS: now(), Tool: event.Tool,
		ArgsSummary:   redactor.Sanitize(event.ArgsSummary, 300),
		ResultSummary: redactor.Sanitize(event.ResultSummary, 300),
		ExitCode:      event.ExitCode, HasExit: event.HasExit,
		StdoutBytes: event.StdoutBytes, StderrBytes: event.StderrBytes,
		DurationMS: event.DurationMS, RawSHA256: event.RawSHA256,
		Error: redactor.Sanitize(event.Error, 300),
	}
}

// persistToolObservation is the dispatcher-side persistence boundary. A
// private observation (recipient-only team raw) is dropped before it can reach
// timeline_sub_events, so another worker cannot read it through
// read_subtimeline. The bool reports whether a row was written.
func persistToolObservation(ctx context.Context, tl *Store, runID, assignmentID string, event ToolEvent, secrets []string) (SubEvent, bool, error) {
	if event.Private {
		return SubEvent{}, false, nil
	}
	event.RunID = runID
	event.AssignmentID = assignmentID
	persisted, err := tl.AppendSubEvent(ctx, subEventFromToolEvent(runID, event, NewSecretRedactor(secrets...)))
	if err != nil {
		return SubEvent{}, false, err
	}
	return persisted, true, nil
}

// reportToolEvent delivers an observation to the sink installed on ctx. A
// worker process has no in-process sink: it writes to its side channel and the
// dispatcher reports the event on its behalf.
type toolEventSinkKey struct{}

// WithToolEventSink attaches the dispatcher's subtimeline sink to ctx.
func WithToolEventSink(ctx context.Context, sink func(ToolEvent)) context.Context {
	if sink == nil {
		return ctx
	}
	return context.WithValue(ctx, toolEventSinkKey{}, sink)
}

func reportToolEvent(ctx context.Context, event ToolEvent) {
	sink, _ := ctx.Value(toolEventSinkKey{}).(func(ToolEvent))
	if sink != nil {
		sink(event)
	}
}
