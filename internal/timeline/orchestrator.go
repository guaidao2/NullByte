package timeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// maxIntentsPerObjective bounds how many different-from intents one objective
// may accumulate. It is a per-objective safety valve, not a global step cap.
const maxIntentsPerObjective = 4

// PlanInput is the read-only state handed to an orchestrator.
type PlanInput struct {
	// RunID identifies the run for bounded on-demand reads. The planner may use
	// it to pull one timeline view; it is not part of the Plan schema.
	RunID string
	Goal  Goal
	// Scope is the run's starting origin (scope/target/authorization), copied
	// from the run_started event. It is not the goal and must be shown to the
	// planner so a remote target is not mistaken for a local workspace.
	Scope string
	Brief string
	// WarRoom is the compact team coordination view (active assignments by
	// objective kind, broadcast/intel columns, dead ends, unresolved deps).
	// When non-empty the planner does not need the raw event tail.
	WarRoom     string
	Events      []Event
	Findings    []Finding
	Assignments []Assignment
}

// Plan is what an orchestrator decides to do next.
type Plan struct {
	Assignments       []AssignmentDraft `json:"assignments,omitempty"`
	CancelAssignments []string          `json:"cancelAssignments,omitempty"`
	Findings          []Finding         `json:"findings,omitempty"`
	GoalAchieved      bool              `json:"goalAchieved"`
	GoalSummary       string            `json:"goalSummary,omitempty"`
	Note              string            `json:"note,omitempty"`
	// CreatedAssignments counts the drafts this plan actually accepted after
	// dedupe and per-objective caps. It is scheduler bookkeeping, not part of
	// the model-facing plan, so it is never serialized.
	CreatedAssignments int `json:"-"`
}

// Planner is the model-facing decision contract. Implementations may be LLM
// backed or deterministic for tests.
type Planner interface {
	Plan(ctx context.Context, input PlanInput) (Plan, error)
}

// Orchestrator reads the timeline and applies one plan. It never executes
// tools and never claims an assignment; it only writes coordination records.
type Orchestrator struct {
	Store          *Store
	Planner        Planner
	MaxAssignments int
	MaxEvents      int
	// Team enables the compact war-room view in the planner prompt.
	Team TeamConfig
}

// RunOnce asks the planner for the next plan and applies it atomically enough
// for the append-only timeline: assignments are deduplicated, findings are
// deduplicated by kind/title/target, and goal achievement is recorded as events.
func (o *Orchestrator) RunOnce(ctx context.Context, runID string) (Plan, error) {
	if o == nil || o.Store == nil {
		return Plan{}, fmt.Errorf("timeline: nil orchestrator store")
	}
	if o.Planner == nil {
		return Plan{}, fmt.Errorf("timeline: nil planner")
	}
	goal, err := o.Store.Goal(ctx, runID)
	if err != nil {
		return Plan{}, err
	}
	events, err := o.Store.List(ctx, runID, Filter{Limit: o.MaxEvents})
	if err != nil {
		return Plan{}, err
	}
	findings, err := o.Store.Findings(ctx, runID, 0)
	if err != nil {
		return Plan{}, err
	}
	assignments, err := o.Store.Assignments(ctx, runID, "")
	if err != nil {
		return Plan{}, err
	}
	briefText := ""
	if brief, berr := o.Store.Brief(ctx, runID); berr == nil {
		briefText = brief.PlanText()
	} else if errors.Is(berr, ErrNotFound) {
		if built, buildErr := BuildBrief(ctx, o.Store, runID, ""); buildErr == nil {
			briefText = built.PlanText()
		}
	}
	warRoomText := ""
	if o.Team.Enabled {
		if room, roomErr := BuildWarRoom(ctx, o.Store, runID, o.Team); roomErr == nil {
			warRoomText = room.Text()
		}
	}
	plan, err := o.Planner.Plan(ctx, PlanInput{
		RunID: runID, Goal: goal, Scope: originScope(ctx, o.Store, runID), Brief: briefText,
		WarRoom: warRoomText, Events: events, Findings: findings, Assignments: assignments,
	})
	if err != nil {
		return Plan{}, err
	}
	limit := o.MaxAssignments
	if limit <= 0 {
		limit = 5
	}
	completed := map[string]bool{}
	objectiveCounts := map[string]int{}
	for _, assignment := range assignments {
		if assignment.Status == AssignmentFailed && strings.TrimSpace(assignment.ToFinding) == "" {
			// The attempt never produced a fact: a crashed child, a cancel, or
			// a run that returned nothing. Counting those against the
			// per-objective cap would let infrastructure noise permanently
			// retire a workable direction. A real failed attempt leaves a
			// finding (a dead end), so it still counts.
			continue
		}
		objectiveCounts[clean(assignment.Target)+"\x00"+clean(assignment.Objective)]++
		if assignment.Status == AssignmentDone {
			completed[assignmentKey(assignment.Target, assignment.Objective, assignment.FromFindings)] = true
		}
	}
	enqueued := false
	var blockedObjectives []string
	for i, draft := range plan.Assignments {
		if i >= limit {
			break
		}
		if strings.TrimSpace(draft.Objective) == "" {
			continue
		}
		draft.FromFindings = o.validFromFindings(ctx, runID, draft.FromFindings)
		if completed[assignmentKey(draft.Target, draft.Objective, draft.FromFindings)] {
			// The objective is already done; do not enqueue it again. This is
			// what keeps a planner from creating an endless duplicate queue.
			continue
		}
		objectiveKey := clean(draft.Target) + "\x00" + clean(draft.Objective)
		if objectiveCounts[objectiveKey] >= maxIntentsPerObjective {
			// Different `from` facts may legitimately open new angles, but an
			// endless rephrasing loop is not progress. Cap per objective, not
			// per run; there is still no global step limit. Record the skip so
			// an exhausted objective is visible instead of silently swallowed.
			blockedObjectives = append(blockedObjectives, clean(draft.Target)+": "+clean(draft.Objective))
			continue
		}
		enqueued = true
		// The planner may only create ordinary work. The first attempt
		// (bootstrap) is seeded by the service, so a model-authored phase
		// cannot forge a second bootstrap pass.
		draft.Phase = AssignmentPhaseSolve
		if _, err := o.Store.Assign(ctx, runID, draft); err != nil {
			return plan, err
		}
		plan.CreatedAssignments++
		objectiveCounts[objectiveKey]++
	}
	existing := map[string]bool{}
	for _, finding := range findings {
		existing[findingKey(finding)] = true
	}
	// Drop dangling or non-evidence references so a written finding only points
	// at real EventEvidence rows on this run's timeline.
	evidenceFacts, err := o.Store.evidenceFactsForFindings(ctx, runID, nil, planEvidenceIDs(plan.Findings))
	if err != nil {
		return plan, err
	}
	recorded := false
	for _, finding := range plan.Findings {
		if strings.TrimSpace(finding.Title) == "" {
			continue
		}
		finding.RunID = runID
		if finding.Actor == "" {
			finding.Actor = "orchestrator"
		}
		kind := strings.ToLower(strings.TrimSpace(finding.Kind))
		if kind == "" {
			kind = FindingLead
		}
		finding.Kind = kind
		if kind == FindingHint {
			// Hints are human guidance; a model may not mint them.
			continue
		}
		// A planner finding has no executing assignment. Strip any
		// model-supplied source assignment and label the provenance so the read
		// path treats it as an unverified lead instead of evidence-linked proof.
		finding = markFindingPlannerProvenance(finding)
		if finding.Status == "" {
			finding.Status = StatusOpen
		}
		if existing[findingKey(finding)] {
			continue
		}
		finding.EvidenceIDs = retainEventIDs(finding.EvidenceIDs, evidenceFacts.events)
		if _, err := o.Store.AddFinding(ctx, finding); err != nil {
			return plan, err
		}
		existing[findingKey(finding)] = true
		recorded = true
	}
	if len(plan.Findings) > 0 {
		kept := plan.Findings[:0]
		for _, finding := range plan.Findings {
			if strings.ToLower(strings.TrimSpace(finding.Kind)) == FindingHint {
				continue
			}
			kept = append(kept, finding)
		}
		plan.Findings = kept
	}
	if strings.TrimSpace(plan.Note) != "" {
		_, _ = o.Store.Append(ctx, Event{
			RunID: runID, Actor: "orchestrator", Kind: EventMessage,
			Summary: "orchestrator", Body: plan.Note,
		})
	}
	if !enqueued && !recorded && !plan.GoalAchieved {
		// The planner was woken by a material change but produced no new work.
		// Record it once so the timeline shows why the run went idle, and the
		// checkpoint below prevents the same no-op from being re-planned.
		body := plan.Note
		if len(blockedObjectives) > 0 {
			body = strings.TrimSpace(body + "\n\nobjective exhausted: " + strings.Join(blockedObjectives, "; "))
		}
		_, _ = o.Store.Append(ctx, Event{
			RunID: runID, Actor: "orchestrator", Kind: EventPlannerNoop,
			Summary: "planner made no material change", Body: body,
		})
	}
	if plan.GoalAchieved {
		if _, err := o.Store.AchieveGoal(ctx, runID, "orchestrator", plan.GoalSummary); err != nil && !errors.Is(err, ErrConflict) {
			return plan, err
		}
	}
	return plan, nil
}

// validFromFindings keeps only real, verified findings as an intent's source
// facts. The store helper applies the same evidence validation as every read
// path: a finding with no evidence, a conclusion, a dangling id, a non-evidence
// event or cross-assignment evidence is an unverified lead. The planner may
// still read it as reference, but it must never become the structural source of
// a new assignment.
func (o *Orchestrator) validFromFindings(ctx context.Context, runID string, requested []string) []string {
	verified, err := o.Store.verifiedFindingIDs(ctx, runID, requested)
	if err != nil {
		return nil
	}
	return verified
}

func findingKey(f Finding) string {
	return strings.ToLower(strings.TrimSpace(f.Kind) + "|" + strings.TrimSpace(f.Title) + "|" + strings.TrimSpace(f.Target))
}

// planEvidenceIDs collects every evidence reference a plan's findings carry.
func planEvidenceIDs(findings []Finding) []string {
	var ids []string
	for _, finding := range findings {
		ids = append(ids, finding.EvidenceIDs...)
	}
	return ids
}

// retainEventIDs lives in flags.go: it is shared with every other evidence
// validator and keeps only real EventEvidence rows.
