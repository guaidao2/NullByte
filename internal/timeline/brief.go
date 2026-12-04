package timeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Brief is the per-run handover state: a compact projection of the graph that
// the planner reads before proposing anything. It is derived data, never a new
// source of truth.
type Brief struct {
	RunID     string `json:"runId"`
	Revision  int    `json:"revision"`
	Goal      string `json:"goal"`
	Frontier  string `json:"frontier"`
	Confirmed string `json:"confirmed"`
	DeadEnds  string `json:"deadEnds"`
	Next      string `json:"next"`
	Budget    string `json:"budget,omitempty"`
	UpdatedAt string `json:"updatedAt"`
	UpdatedBy string `json:"updatedBy,omitempty"`
}

// Brief returns the stored handover state, or ErrNotFound.
func (s *Store) Brief(ctx context.Context, runID string) (Brief, error) {
	runID = clean(runID)
	if runID == "" {
		return Brief{}, ErrInvalid
	}
	var brief Brief
	err := s.st.DB.QueryRowContext(ctx, `SELECT run_id, revision, goal, frontier, confirmed,
		dead_ends, next, budget, updated_at, updated_by FROM timeline_briefs WHERE run_id=?`, runID).
		Scan(&brief.RunID, &brief.Revision, &brief.Goal, &brief.Frontier, &brief.Confirmed,
			&brief.DeadEnds, &brief.Next, &brief.Budget, &brief.UpdatedAt, &brief.UpdatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return Brief{}, ErrNotFound
	}
	return brief, err
}

// SaveBrief upserts the handover state and bumps its revision.
func (s *Store) SaveBrief(ctx context.Context, brief Brief) (Brief, error) {
	brief.RunID = clean(brief.RunID)
	if brief.RunID == "" {
		return Brief{}, ErrInvalid
	}
	brief.UpdatedAt = now()
	if brief.UpdatedBy == "" {
		brief.UpdatedBy = "orchestrator"
	}
	_, err := s.st.DB.ExecContext(ctx, `INSERT INTO timeline_briefs
		(run_id, revision, goal, frontier, confirmed, dead_ends, next, budget, updated_at, updated_by)
		VALUES (?, 1, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(run_id) DO UPDATE SET
			revision = revision + 1,
			goal = excluded.goal,
			frontier = excluded.frontier,
			confirmed = excluded.confirmed,
			dead_ends = excluded.dead_ends,
			next = excluded.next,
			budget = excluded.budget,
			updated_at = excluded.updated_at,
			updated_by = excluded.updated_by`,
		brief.RunID, brief.Goal, brief.Frontier, brief.Confirmed, brief.DeadEnds,
		brief.Next, brief.Budget, brief.UpdatedAt, brief.UpdatedBy)
	if err != nil {
		return Brief{}, err
	}
	return s.Brief(ctx, brief.RunID)
}

// BuildBrief derives a compact handover from the current graph. It is
// deterministic and bounded: the planner sees titles and summaries, never the
// whole event log.
func BuildBrief(ctx context.Context, st *Store, runID, next string) (Brief, error) {
	if st == nil {
		return Brief{}, fmt.Errorf("timeline: nil store")
	}
	runID = clean(runID)
	if runID == "" {
		return Brief{}, ErrInvalid
	}
	goal, err := st.Goal(ctx, runID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Brief{}, err
	}
	findings, err := st.Findings(ctx, runID, 0)
	if err != nil {
		return Brief{}, err
	}
	assignments, err := st.Assignments(ctx, runID, "")
	if err != nil {
		return Brief{}, err
	}
	var confirmed, dead []string
	for _, finding := range findings {
		line := fmt.Sprintf("- [%s] %s%s: %s", finding.ID, findingPlannerLabel(finding), finding.Title, findingSummary(finding))
		switch {
		case finding.Kind == FindingNegative || finding.FactKind == FindingNegative:
			dead = append(dead, line)
		case finding.Kind == FindingHint:
			// Hints are rendered separately.
		default:
			confirmed = append(confirmed, line)
		}
	}
	if len(confirmed) > 40 {
		confirmed = confirmed[len(confirmed)-40:]
	}
	if len(dead) > 10 {
		dead = dead[len(dead)-10:]
	}
	var frontier []string
	for _, assignment := range assignments {
		if assignment.Status != AssignmentPending && assignment.Status != AssignmentRunning {
			continue
		}
		from := strings.Join(assignment.FromFindings, ",")
		if from == "" {
			from = "-"
		}
		frontier = append(frontier, fmt.Sprintf("- [%s] from %s -> %s (%s)", assignment.ID, from, assignment.Objective, assignment.Status))
	}
	goalText := ""
	if goal.Status != "" {
		goalText = goal.Description
		if goal.Acceptance != "" {
			goalText += "\nAcceptance: " + goal.Acceptance
		}
	}
	return Brief{
		RunID: runID, Goal: goalText,
		Frontier:  strings.Join(frontier, "\n"),
		Confirmed: strings.Join(confirmed, "\n"),
		DeadEnds:  strings.Join(dead, "\n"),
		Next:      strings.TrimSpace(next),
	}, nil
}

func (b Brief) Text() string {
	var sb strings.Builder
	if b.Goal != "" {
		sb.WriteString("## Goal\n" + b.Goal + "\n\n")
	}
	if b.Frontier != "" {
		sb.WriteString("## Frontier\n" + b.Frontier + "\n\n")
	}
	if b.Confirmed != "" {
		sb.WriteString("## Confirmed facts\n" + b.Confirmed + "\n\n")
	}
	if b.DeadEnds != "" {
		sb.WriteString("## Dead ends\n" + b.DeadEnds + "\n\n")
	}
	if b.Next != "" {
		sb.WriteString("## Next\n" + b.Next + "\n\n")
	}
	if b.Budget != "" {
		sb.WriteString("## Budget\n" + b.Budget + "\n\n")
	}
	return strings.TrimSpace(sb.String())
}

func (b Brief) PlanText() string {
	var sb strings.Builder
	if b.Next != "" {
		sb.WriteString("## Handover\n" + b.Next + "\n\n")
	}
	if b.Budget != "" {
		sb.WriteString("## Budget\n" + b.Budget + "\n\n")
	}
	return strings.TrimSpace(sb.String())
}

func findingSummary(f Finding) string {
	if strings.TrimSpace(f.Summary) != "" {
		return clipText(f.Summary, 240)
	}
	if strings.TrimSpace(f.Detail) != "" {
		return clipText(f.Detail, 240)
	}
	return clipText(f.Body, 240)
}
