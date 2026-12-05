package timeline

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/guaidao2/nullbyte/internal/agent"
	"github.com/guaidao2/nullbyte/internal/llm"
)

// errPlannerReadWindowClosed marks a bounded read loop that hit its wall clock.
// Plan uses it to fall back to the legacy single-shot planner instead of failing
// the whole run: time is a budget, not a correctness condition.
var errPlannerReadWindowClosed = errors.New("timeline: planner read window closed")

// The planner read loop is the second consumer of the bounded timeline tool.
// The planner no longer receives a recent-events window and all findings in one
// prompt: it gets a compact overview, may pull only the slices it needs, and
// stops either when the model emits a plan (no tool call) or when the optional
// wall clock closes. There is no step cap; the wall clock is the only bound.

// plannerReadSystem keeps every planner rule and adds the read-only tool
// contract. The legacy no-store path still uses plannerSystem unchanged.
const plannerToolInstructions = `

## Reading the timeline
You have exactly one tool: the read-only timeline tool. It is a bounded
projection of this run (overview, frontier, get, search, neighbors) and it can
never write, execute shell, or return the whole timeline.
- The user message already contains a compact overview: goal, counts, open
  intents, recent findings and dead ends.
- Pull more only when the decision needs it: query="frontier" for the open
  queue, query="get" with a record id for one detail, query="search" with text
  for older facts, query="neighbors" for adjacency. Keep limit small.
- Do not try to page through the whole timeline. If the overview is enough to
  decide, answer immediately.
- When you stop calling tools, return ONE JSON object only, in the plan shape
  documented above, with no Markdown and no prose.`

// planRead runs the bounded planner loop. It returns the same Plan contract as
// the legacy single-shot path.
func (p *LLMPlanner) planRead(ctx context.Context, input PlanInput, runID string) (Plan, error) {
	readCtx := ctx
	cancel := func() {}
	if p.ReadBudget > 0 {
		readCtx, cancel = context.WithTimeout(ctx, p.ReadBudget)
	}
	defer cancel()

	tool := NewTimelineTool(p.Store, runID, input.Goal)
	overview, err := tool.compactOverviewText(readCtx, 10)
	if err != nil {
		if readCtx.Err() != nil {
			return Plan{}, fmt.Errorf("%w: %v", errPlannerReadWindowClosed, readCtx.Err())
		}
		return Plan{}, err
	}

	runner := &agent.Runner{
		Provider: p.Provider, Model: p.Model, Executor: tool,
		// 0 means no iteration cap: the wall clock (or a final plan) is the
		// only stop condition, exactly like the rest of the kernel.
		MaxIterations: 0, MaxToolChars: 24000,
		Archive: p.Archive, ArchiveSource: "planner",
	}
	settings := p.settings()
	runner.ContextWindow = settings.ContextWindow
	runner.CompactKeep = 16
	result, err := runner.Run(readCtx, agent.TurnRequest{
		System: plannerSystem + plannerToolInstructions,
		Messages: []llm.Message{{
			Role: "user", Content: plannerReadInputText(input, overview),
		}},
		MaxTokens:      settings.MaxTokens,
		Temperature:    settings.Temperature,
		TemperatureSet: settings.TemperatureSet,
	})
	if err != nil {
		if readCtx.Err() != nil && ctx.Err() == nil {
			return Plan{}, fmt.Errorf("%w: %v", errPlannerReadWindowClosed, readCtx.Err())
		}
		return Plan{}, err
	}
	plan, parseErr := ParsePlan(result.Content)
	if parseErr == nil {
		return plan, nil
	}
	if ctx.Err() != nil {
		return Plan{}, ctx.Err()
	}
	// Malformed plan JSON keeps the historical repair behavior. The read
	// window only bounds the tool loop; a repair turn is a separate short call.
	repaired, repairErr := p.repairPlan(ctx, result.Content, parseErr)
	if repairErr == nil {
		return repaired, nil
	}
	return Plan{}, fmt.Errorf("timeline: planner JSON invalid after repair: %w (repair: %v)", parseErr, repairErr)
}

// compactOverviewText renders the bounded first-round overview. It is a
// projection: no event bodies, no subtimeline, no full finding list.
func (t *TimelineTool) compactOverviewText(ctx context.Context, limit int) (string, error) {
	runID := clean(t.RunID)
	view, err := t.overview(ctx, runID, limit)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("## Compact overview (bounded)\n")
	b.WriteString("Goal: [" + view.Goal.Status + "] " + clipText(view.Goal.Description, 400) + "\n")
	if view.Goal.Acceptance != "" {
		b.WriteString("Acceptance: " + clipText(view.Goal.Acceptance, 300) + "\n")
	}
	fmt.Fprintf(&b, "Counts: events=%d evidence=%d findings=%d assignments=%d open=%d\n",
		view.Counts.Events, view.Counts.Evidence, view.Counts.Findings,
		view.Counts.Assignments, view.Counts.OpenAssignments)
	b.WriteString("\nOpen intents (newest first, bounded):\n")
	if len(view.OpenAssignments) == 0 {
		b.WriteString("(none)\n")
	}
	for _, assignment := range view.OpenAssignments {
		from := strings.Join(assignment.FromFindings, ",")
		if from == "" {
			from = "-"
		}
		fmt.Fprintf(&b, "- [%s] from %s -> %s (%s/%s)\n", assignment.ID, from,
			clipText(assignment.Objective, 200), assignment.Role, assignment.Status)
	}
	b.WriteString("\nRecent findings (bounded):\n")
	if len(view.RecentFindings) == 0 {
		b.WriteString("(none)\n")
	}
	for _, finding := range view.RecentFindings {
		fmt.Fprintf(&b, "- [%s/%s] %s%s: %s\n", finding.ID, finding.Kind,
			findingPlannerLabel(finding), clipText(finding.Title, 160), clipText(findingSummary(finding), 240))
	}
	b.WriteString("\nDead ends (bounded):\n")
	if len(view.DeadEnds) == 0 {
		b.WriteString("(none)\n")
	}
	for _, finding := range view.DeadEnds {
		fmt.Fprintf(&b, "- [%s] %s%s: %s\n", finding.ID, findingPlannerLabel(finding),
			clipText(finding.Title, 160), clipText(findingSummary(finding), 240))
	}
	if view.RecentGoalCandidate != nil {
		b.WriteString("\nGoal candidate (signal, not achievement):\n")
		fmt.Fprintf(&b, "- [%s] %s: %s\n", view.RecentGoalCandidate.TS,
			clipText(view.RecentGoalCandidate.Target, 160),
			clipText(view.RecentGoalCandidate.Summary, 240))
	}
	fmt.Fprintf(&b, "\nBounds: limit=%d assignmentsTruncated=%t findingsTruncated=%t deadEndsTruncated=%t\n",
		view.Bounds.Limit, view.Bounds.AssignmentsTruncated,
		view.Bounds.FindingsTruncated, view.Bounds.DeadEndsTruncated)
	return b.String(), nil
}

// plannerReadInputText is the first-round user message in bounded mode. It
// intentionally omits the unbounded planInputText lists; the tool provides
// detail on demand.
func plannerReadInputText(input PlanInput, overview string) string {
	var b strings.Builder
	b.WriteString("## Goal\n")
	b.WriteString(input.Goal.Description)
	if input.Goal.Acceptance != "" {
		b.WriteString("\nAcceptance: " + input.Goal.Acceptance)
	}
	b.WriteString("\n\n## Starting scope\n")
	if strings.TrimSpace(input.Scope) == "" {
		b.WriteString("(not recorded)\n")
	} else {
		b.WriteString(clipText(input.Scope, promptFieldLimit) + "\n")
		b.WriteString("This is the authorized origin. Stay inside it; if it names a URL or host, target that endpoint instead of assuming a local workspace challenge.\n")
	}
	if strings.TrimSpace(input.Brief) != "" {
		b.WriteString("\n## Campaign brief\n")
		b.WriteString(clipText(input.Brief, 6000) + "\n")
	}
	b.WriteString("\n## Hints (human guidance, not evidence)\n")
	hints := 0
	for _, finding := range input.Findings {
		if finding.Kind != FindingHint {
			continue
		}
		hints++
		if hints > 10 {
			break
		}
		fmt.Fprintf(&b, "- %s\n", clipText(finding.Body, promptFieldLimit))
	}
	if hints == 0 {
		b.WriteString("(none)\n")
	}
	b.WriteString("\n" + overview)
	b.WriteString("\n\n## Next step\n")
	b.WriteString("Use the timeline tool only if this overview is not enough. ")
	b.WriteString("When you have enough, return the plan JSON object and no prose.")
	return b.String()
}
