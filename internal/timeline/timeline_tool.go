package timeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/guaidao2/nullbyte/internal/llm"
)

// The timeline tool is a bounded, read-only projection of one run. It is the
// agent-facing counterpart of the console read model in console.go: the worker
// and the planner can pull the overview, the frontier, one record or a capped
// search/neighbourhood on demand instead of receiving a recent-events window in
// their prompt. It never writes, never reads the subtimeline and never returns
// an unbounded list.
const (
	DefaultTimelineToolLimit = 20
	MaxTimelineToolLimit     = 50
	DefaultTimelineToolDepth = 1
	MaxTimelineToolDepth     = 2
)

// TimelineToolSpec is the single tool schema shared by the worker and planner.
func TimelineToolSpec() llm.ToolSpec {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{
				"type":        "string",
				"enum":        []string{"overview", "frontier", "get", "search", "neighbors"},
				"description": "Which bounded view to read.",
			},
			"id": map[string]any{
				"type":        "string",
				"description": "Record id for get/neighbors (event, finding or assignment).",
			},
			"text": map[string]any{
				"type":        "string",
				"description": "Substring to search for with search.",
			},
			"type": map[string]any{
				"type":        "string",
				"enum":        []string{"event", "finding", "assignment"},
				"description": "Optional record type for get/neighbors; inferred when omitted.",
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": "Maximum rows per list (default 20, max 50).",
			},
			"depth": map[string]any{
				"type":        "integer",
				"description": "Neighbourhood depth for get/neighbors (1 or 2).",
			},
		},
		"required": []string{"query"},
	}
	raw, _ := json.Marshal(schema)
	return llm.ToolSpec{
		Name: "timeline",
		Description: "Read this run's append-only timeline through a bounded, read-only view. " +
			"query=overview (counts, goal, open assignments, recent findings, dead ends), " +
			"frontier (open queue + recent findings), get (one record by id), " +
			"search (text match) or neighbors (adjacency of one record). " +
			"Never returns the whole timeline; every truncated list is flagged.",
		Parameters: raw,
	}
}

// ClampTimelineToolLimit bounds one tool list.
func ClampTimelineToolLimit(n int) int {
	if n <= 0 {
		return DefaultTimelineToolLimit
	}
	if n > MaxTimelineToolLimit {
		return MaxTimelineToolLimit
	}
	return n
}

// ClampTimelineToolDepth bounds the neighbourhood depth.
func ClampTimelineToolDepth(n int) int {
	if n <= 0 {
		return DefaultTimelineToolDepth
	}
	if n > MaxTimelineToolDepth {
		return MaxTimelineToolDepth
	}
	return n
}

// TimelineToolArgs is the decoded argument shape of the timeline tool.
type TimelineToolArgs struct {
	Query string `json:"query"`
	ID    string `json:"id"`
	Text  string `json:"text"`
	Type  string `json:"type"`
	Limit int    `json:"limit"`
	Depth int    `json:"depth"`
}

// TimelineTool is the bound reader. Goal is only a read-only fallback for a run
// whose goal row has not been seeded yet; it is never persisted.
type TimelineTool struct {
	Store *Store
	RunID string
	Goal  Goal
}

// NewTimelineTool binds one store and run for a worker or planner turn.
func NewTimelineTool(store *Store, runID string, goal Goal) *TimelineTool {
	return &TimelineTool{Store: store, RunID: strings.TrimSpace(runID), Goal: goal}
}

// Specs implements agent.Executor for a planner that has only this tool.
func (t *TimelineTool) Specs() []llm.ToolSpec { return []llm.ToolSpec{TimelineToolSpec()} }

// Execute implements agent.Executor. It returns the JSON view or a wrapped
// ErrInvalid/ErrNotFound so a caller can map the failure.
func (t *TimelineTool) Execute(ctx context.Context, call llm.ToolCall) (string, error) {
	var args TimelineToolArgs
	raw := strings.TrimSpace(string(call.Arguments))
	if raw == "" {
		raw = "{}"
	}
	if err := decodeJSONObjectStrict(raw, &args); err != nil {
		return "", fmt.Errorf("timeline: invalid arguments: %w", err)
	}
	view, err := t.Query(ctx, args)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(view)
	if err != nil {
		return "", fmt.Errorf("timeline: encode %s view: %w", args.Query, err)
	}
	return string(encoded), nil
}

// Query dispatches one bounded read. It is exported so tests and a future
// in-process caller can use the same path without a tool call envelope. The
// returned view is the presentation copy: unverified legacy events gain the
// text marker here, never in the stored row.
func (t *TimelineTool) Query(ctx context.Context, args TimelineToolArgs) (any, error) {
	view, err := t.query(ctx, args)
	if err != nil {
		return nil, err
	}
	return decorateTimelineView(view), nil
}

// decorateTimelineView applies displayEvent to every event a planner/worker
// reads through the tool. Findings already carry derived Unverified fields.
func decorateTimelineView(view any) any {
	switch v := view.(type) {
	case TimelineDetailView:
		if v.Event != nil {
			event := displayEvent(*v.Event)
			v.Event = &event
		}
		v.Evidence = DisplayEvents(v.Evidence)
		v.Related = DisplayEvents(v.Related)
		v.AssignmentEvents = DisplayEvents(v.AssignmentEvents)
		v.Provenance = DisplayEvents(v.Provenance)
		return v
	case TimelineNeighborsView:
		v.Events = DisplayEvents(v.Events)
		return v
	case timelineOverviewView:
		if v.RecentGoalCandidate != nil {
			event := displayEvent(*v.RecentGoalCandidate)
			v.RecentGoalCandidate = &event
		}
		return v
	case ConsoleSearch:
		for i := range v.Items {
			if v.Items[i].Event != nil {
				event := displayEvent(*v.Items[i].Event)
				v.Items[i].Event = &event
			}
		}
		return v
	}
	return view
}

func (t *TimelineTool) query(ctx context.Context, args TimelineToolArgs) (any, error) {
	if t == nil || t.Store == nil {
		return nil, fmt.Errorf("timeline: read tool is not configured: %w", ErrInvalid)
	}
	runID := clean(t.RunID)
	if runID == "" {
		return nil, fmt.Errorf("timeline: read tool has no run: %w", ErrInvalid)
	}
	limit := ClampTimelineToolLimit(args.Limit)
	depth := ClampTimelineToolDepth(args.Depth)
	switch strings.ToLower(strings.TrimSpace(args.Query)) {
	case "overview":
		return t.overview(ctx, runID, limit)
	case "frontier":
		return t.frontier(ctx, runID, limit)
	case "get":
		return t.Get(ctx, runID, args.ID, args.Type, limit, depth)
	case "search":
		return t.search(ctx, runID, args.Text, limit)
	case "neighbors":
		return t.Neighbors(ctx, runID, args.ID, args.Type, limit, depth)
	default:
		return nil, fmt.Errorf("timeline: query must be overview, frontier, get, search or neighbors: %w", ErrInvalid)
	}
}

type timelineListBounds struct {
	Limit                int  `json:"limit"`
	AssignmentsTruncated bool `json:"assignmentsTruncated"`
	FindingsTruncated    bool `json:"findingsTruncated"`
	DeadEndsTruncated    bool `json:"deadEndsTruncated"`
}

type timelineOverviewView struct {
	Goal                Goal               `json:"goal"`
	Counts              ConsoleCounts      `json:"counts"`
	OpenAssignments     []Assignment       `json:"openAssignments"`
	RecentFindings      []Finding          `json:"recentFindings"`
	DeadEnds            []Finding          `json:"deadEnds"`
	RecentGoalCandidate *Event             `json:"recentGoalCandidate,omitempty"`
	Bounds              timelineListBounds `json:"bounds"`
}

type timelineFrontierBounds struct {
	AssignmentLimit      int  `json:"assignmentLimit"`
	FindingLimit         int  `json:"findingLimit"`
	DeadEndLimit         int  `json:"deadEndLimit"`
	AssignmentsTruncated bool `json:"assignmentsTruncated"`
	FindingsTruncated    bool `json:"findingsTruncated"`
	DeadEndsTruncated    bool `json:"deadEndsTruncated"`
}

type timelineFrontierView struct {
	Assignments []Assignment           `json:"assignments"`
	Findings    []Finding              `json:"findings"`
	DeadEnds    []Finding              `json:"deadEnds"`
	Counts      ConsoleFrontierCounts  `json:"counts"`
	Bounds      timelineFrontierBounds `json:"bounds"`
}

func (t *TimelineTool) readGoal(ctx context.Context, runID string) (Goal, error) {
	goal, err := t.Store.Goal(ctx, runID)
	if err == nil {
		return goal, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Goal{}, err
	}
	goal = t.Goal
	goal.RunID = runID
	if strings.TrimSpace(goal.Status) == "" {
		goal.Status = GoalOpen
	}
	return goal, nil
}

// deadEnds reads the newest negative findings, one extra row to know whether
// the requested window is truncated.
func (t *TimelineTool) deadEnds(ctx context.Context, runID string, limit int) ([]Finding, bool, error) {
	findings, err := t.Store.findingsWhere(ctx, runID,
		`AND (kind=? OR fact_kind=?) ORDER BY ts DESC, seq DESC LIMIT ?`,
		FindingNegative, FindingNegative, limit+1)
	if err != nil {
		return nil, false, err
	}
	truncated := len(findings) > limit
	if truncated {
		findings = findings[:limit]
	}
	return findings, truncated, nil
}

func (t *TimelineTool) overview(ctx context.Context, runID string, limit int) (timelineOverviewView, error) {
	goal, err := t.readGoal(ctx, runID)
	if err != nil {
		return timelineOverviewView{}, err
	}
	overview, err := t.Store.Overview(ctx, runID, goal, limit)
	if err != nil {
		return timelineOverviewView{}, err
	}
	frontier, err := t.Store.Frontier(ctx, runID, limit, limit)
	if err != nil {
		return timelineOverviewView{}, err
	}
	dead, deadTruncated, err := t.deadEnds(ctx, runID, limit)
	if err != nil {
		return timelineOverviewView{}, err
	}
	return timelineOverviewView{
		Goal:                overview.Goal,
		Counts:              overview.Counts,
		OpenAssignments:     frontier.Assignments,
		RecentFindings:      frontier.Findings,
		DeadEnds:            dead,
		RecentGoalCandidate: overview.RecentGoalCandidate,
		Bounds: timelineListBounds{
			Limit:                limit,
			AssignmentsTruncated: frontier.Bounds.AssignmentsTruncated,
			FindingsTruncated:    frontier.Bounds.FindingsTruncated,
			DeadEndsTruncated:    deadTruncated,
		},
	}, nil
}

func (t *TimelineTool) frontier(ctx context.Context, runID string, limit int) (timelineFrontierView, error) {
	frontier, err := t.Store.Frontier(ctx, runID, limit, limit)
	if err != nil {
		return timelineFrontierView{}, err
	}
	dead, deadTruncated, err := t.deadEnds(ctx, runID, limit)
	if err != nil {
		return timelineFrontierView{}, err
	}
	return timelineFrontierView{
		Assignments: frontier.Assignments,
		Findings:    frontier.Findings,
		DeadEnds:    dead,
		Counts:      frontier.Counts,
		Bounds: timelineFrontierBounds{
			AssignmentLimit:      limit,
			FindingLimit:         limit,
			DeadEndLimit:         limit,
			AssignmentsTruncated: frontier.Bounds.AssignmentsTruncated,
			FindingsTruncated:    frontier.Bounds.FindingsTruncated,
			DeadEndsTruncated:    deadTruncated,
		},
	}, nil
}

func (t *TimelineTool) search(ctx context.Context, runID, text string, limit int) (ConsoleSearch, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return ConsoleSearch{}, fmt.Errorf("timeline: search requires text: %w", ErrInvalid)
	}
	return t.Store.SearchTimeline(ctx, runID, SearchQuery{Text: text, Type: "all", Limit: limit})
}

// TimelineDetailView is one record plus its bounded neighbourhood. Only the
// fields for the requested record type are populated.
type TimelineDetailView struct {
	Type             string               `json:"type"`
	Event            *Event               `json:"event,omitempty"`
	Finding          *Finding             `json:"finding,omitempty"`
	Assignment       *Assignment          `json:"assignment,omitempty"`
	Evidence         []Event              `json:"evidence,omitempty"`
	Related          []Event              `json:"related,omitempty"`
	SourceAssignment *Assignment          `json:"sourceAssignment,omitempty"`
	AssignmentEvents []Event              `json:"assignmentEvents,omitempty"`
	Dependents       []Assignment         `json:"dependents,omitempty"`
	Provenance       []Event              `json:"provenance,omitempty"`
	FromFindings     []Finding            `json:"fromFindings,omitempty"`
	ToFinding        *Finding             `json:"toFinding,omitempty"`
	Bounds           timelineDetailBounds `json:"bounds"`
}

type timelineDetailBounds struct {
	LinkLimit         int  `json:"linkLimit"`
	Depth             int  `json:"depth"`
	EvidenceTruncated bool `json:"evidenceTruncated"`
	RelatedCapped     bool `json:"relatedCapped"`
	DependentsCapped  bool `json:"dependentsCapped"`
	ProvenanceCapped  bool `json:"provenanceCapped"`
	EventsCapped      bool `json:"eventsCapped"`
	FromTruncated     bool `json:"fromTruncated"`
	Truncated         bool `json:"truncated"`
}

// Get resolves one record by id. When type is empty it tries event, finding
// and assignment in that order. Missing ids return ErrNotFound (a 404).
func (t *TimelineTool) Get(ctx context.Context, runID, id, recordType string, limit, depth int) (TimelineDetailView, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return TimelineDetailView{}, fmt.Errorf("timeline: get requires id: %w", ErrInvalid)
	}
	// Console detail links keep their own 20-row contract; the tool limit may
	// be larger, but one neighbourhood never expands past that hard cap.
	linkLimit := limit
	if linkLimit <= 0 {
		linkLimit = DefaultTimelineToolLimit
	}
	if linkLimit > MaxDetailLinks {
		linkLimit = MaxDetailLinks
	}
	switch strings.ToLower(strings.TrimSpace(recordType)) {
	case "event":
		event, err := t.Store.EventByID(ctx, runID, id)
		if err != nil {
			return TimelineDetailView{}, err
		}
		return t.eventDetail(ctx, runID, event, linkLimit, depth)
	case "finding":
		finding, err := t.Store.FindingByID(ctx, runID, id)
		if err != nil {
			return TimelineDetailView{}, err
		}
		return t.findingDetail(ctx, runID, finding, linkLimit, depth)
	case "assignment":
		assignment, err := t.Store.AssignmentByID(ctx, runID, id)
		if err != nil {
			return TimelineDetailView{}, err
		}
		return t.assignmentDetail(ctx, runID, assignment, linkLimit, depth)
	case "":
		if event, err := t.Store.EventByID(ctx, runID, id); err == nil {
			return t.eventDetail(ctx, runID, event, linkLimit, depth)
		} else if !errors.Is(err, ErrNotFound) {
			return TimelineDetailView{}, err
		}
		if finding, err := t.Store.FindingByID(ctx, runID, id); err == nil {
			return t.findingDetail(ctx, runID, finding, linkLimit, depth)
		} else if !errors.Is(err, ErrNotFound) {
			return TimelineDetailView{}, err
		}
		if assignment, err := t.Store.AssignmentByID(ctx, runID, id); err == nil {
			return t.assignmentDetail(ctx, runID, assignment, linkLimit, depth)
		} else {
			return TimelineDetailView{}, err
		}
	default:
		return TimelineDetailView{}, fmt.Errorf("timeline: type must be event, finding or assignment: %w", ErrInvalid)
	}
}

func (t *TimelineTool) eventDetail(ctx context.Context, runID string, event Event, limit, depth int) (TimelineDetailView, error) {
	view := TimelineDetailView{Type: "event", Event: &event, Bounds: timelineDetailBounds{LinkLimit: limit, Depth: depth}}
	var finding *Finding
	if event.FindingID != "" {
		if item, err := t.Store.FindingByID(ctx, runID, event.FindingID); err == nil {
			finding = &item
			view.Finding = finding
		}
	}
	evidence, err := t.Store.EventsByIDs(ctx, runID, event.EvidenceIDs, limit)
	if err != nil {
		return TimelineDetailView{}, err
	}
	view.Evidence = evidence
	view.Bounds.EvidenceTruncated = len(event.EvidenceIDs) > len(evidence)
	related, err := t.Store.EventsReferencingEvidence(ctx, runID, event.ID, limit)
	if err != nil {
		return TimelineDetailView{}, err
	}
	view.Related = related
	view.Bounds.RelatedCapped = len(related) >= limit
	if finding != nil && finding.SourceAssignmentID != "" {
		if assignment, err := t.Store.AssignmentByID(ctx, runID, finding.SourceAssignmentID); err == nil {
			view.SourceAssignment = &assignment
		}
		if events, err := t.Store.EventsForAssignment(ctx, runID, finding.SourceAssignmentID, limit); err == nil {
			view.AssignmentEvents = events
			view.Bounds.EventsCapped = len(events) >= limit
		}
	}
	if depth >= 2 && finding != nil {
		dependents, err := t.Store.AssignmentsUsingFinding(ctx, runID, finding.ID)
		if err != nil {
			return TimelineDetailView{}, err
		}
		view.Dependents = trimAssignments(dependents, limit)
		view.Bounds.DependentsCapped = len(dependents) > len(view.Dependents)
	}
	view.Bounds.Truncated = view.Bounds.EvidenceTruncated || view.Bounds.RelatedCapped ||
		view.Bounds.DependentsCapped || view.Bounds.EventsCapped
	return view, nil
}

func (t *TimelineTool) findingDetail(ctx context.Context, runID string, finding Finding, limit, depth int) (TimelineDetailView, error) {
	view := TimelineDetailView{Type: "finding", Finding: &finding, Bounds: timelineDetailBounds{LinkLimit: limit, Depth: depth}}
	if finding.SourceAssignmentID != "" {
		if assignment, err := t.Store.AssignmentByID(ctx, runID, finding.SourceAssignmentID); err == nil {
			view.SourceAssignment = &assignment
		}
		if events, err := t.Store.EventsForAssignment(ctx, runID, finding.SourceAssignmentID, limit); err == nil {
			view.AssignmentEvents = events
			view.Bounds.EventsCapped = len(events) >= limit
		}
	}
	dependents, err := t.Store.AssignmentsUsingFinding(ctx, runID, finding.ID)
	if err != nil {
		return TimelineDetailView{}, err
	}
	view.Dependents = trimAssignments(dependents, limit)
	view.Bounds.DependentsCapped = len(dependents) > len(view.Dependents) || len(dependents) >= limit
	evidence, err := t.Store.EventsByIDs(ctx, runID, finding.EvidenceIDs, limit)
	if err != nil {
		return TimelineDetailView{}, err
	}
	view.Evidence = evidence
	view.Bounds.EvidenceTruncated = len(finding.EvidenceIDs) > len(evidence)
	provenance, err := t.Store.EventsForFinding(ctx, runID, finding.ID, limit)
	if err != nil {
		return TimelineDetailView{}, err
	}
	view.Provenance = provenance
	view.Bounds.ProvenanceCapped = len(provenance) >= limit
	if depth >= 2 {
		for _, dependent := range view.Dependents {
			events, err := t.Store.EventsForAssignment(ctx, runID, dependent.ID, limit)
			if err != nil {
				return TimelineDetailView{}, err
			}
			view.AssignmentEvents = append(view.AssignmentEvents, events...)
		}
		view.AssignmentEvents = trimEvents(view.AssignmentEvents, limit)
	}
	view.Bounds.Truncated = view.Bounds.EvidenceTruncated || view.Bounds.DependentsCapped ||
		view.Bounds.ProvenanceCapped || view.Bounds.EventsCapped
	return view, nil
}

func (t *TimelineTool) assignmentDetail(ctx context.Context, runID string, assignment Assignment, limit, depth int) (TimelineDetailView, error) {
	view := TimelineDetailView{Type: "assignment", Assignment: &assignment, Bounds: timelineDetailBounds{LinkLimit: limit, Depth: depth}}
	from, err := t.Store.FindingsByIDs(ctx, runID, assignment.FromFindings, limit)
	if err != nil {
		return TimelineDetailView{}, err
	}
	view.FromFindings = from
	view.Bounds.FromTruncated = len(assignment.FromFindings) > len(from)
	if assignment.ToFinding != "" {
		if finding, err := t.Store.FindingByID(ctx, runID, assignment.ToFinding); err == nil {
			view.ToFinding = &finding
		}
	}
	events, err := t.Store.EventsForAssignment(ctx, runID, assignment.ID, limit)
	if err != nil {
		return TimelineDetailView{}, err
	}
	view.AssignmentEvents = events
	view.Bounds.EventsCapped = len(events) >= limit
	if depth >= 2 {
		for _, finding := range view.FromFindings {
			evidence, err := t.Store.EventsByIDs(ctx, runID, finding.EvidenceIDs, limit)
			if err != nil {
				return TimelineDetailView{}, err
			}
			view.Evidence = append(view.Evidence, evidence...)
		}
		view.Evidence = trimEvents(view.Evidence, limit)
	}
	view.Bounds.Truncated = view.Bounds.FromTruncated || view.Bounds.EventsCapped
	return view, nil
}

// TimelineNeighborsView is the flat adjacency of one record. It never carries
// a body copy of the root record and never exceeds the requested list cap.
type TimelineNeighborsView struct {
	Type        string                  `json:"type"`
	ID          string                  `json:"id"`
	Assignments []Assignment            `json:"assignments"`
	Findings    []Finding               `json:"findings"`
	Events      []Event                 `json:"events"`
	Bounds      timelineNeighborsBounds `json:"bounds"`
}

type timelineNeighborsBounds struct {
	Limit     int  `json:"limit"`
	Depth     int  `json:"depth"`
	Truncated bool `json:"truncated"`
}

// Neighbors resolves one record and flattens its immediate edges into typed,
// capped lists. depth=2 adds one extra hop using the detail expansion.
func (t *TimelineTool) Neighbors(ctx context.Context, runID, id, recordType string, limit, depth int) (TimelineNeighborsView, error) {
	detail, err := t.Get(ctx, runID, id, recordType, limit, depth)
	if err != nil {
		return TimelineNeighborsView{}, err
	}
	view := TimelineNeighborsView{
		Type: detail.Type, ID: strings.TrimSpace(id),
		Assignments: []Assignment{}, Findings: []Finding{}, Events: []Event{},
		Bounds: timelineNeighborsBounds{Limit: ClampTimelineToolLimit(limit), Depth: ClampTimelineToolDepth(depth)},
	}
	assignments := []Assignment{}
	findings := []Finding{}
	events := []Event{}
	// The root record is not its own neighbour; only its edges are returned.
	if detail.SourceAssignment != nil {
		assignments = append(assignments, *detail.SourceAssignment)
	}
	assignments = append(assignments, detail.Dependents...)
	if detail.ToFinding != nil {
		findings = append(findings, *detail.ToFinding)
	}
	findings = append(findings, detail.FromFindings...)
	events = append(events, detail.Evidence...)
	events = append(events, detail.Related...)
	events = append(events, detail.AssignmentEvents...)
	events = append(events, detail.Provenance...)

	assignments, assignCapped := uniqueAssignments(assignments, limit)
	findings, findingCapped := uniqueFindings(findings, limit)
	events, eventCapped := uniqueEvents(events, limit)
	view.Assignments, view.Findings, view.Events = assignments, findings, events
	view.Bounds.Truncated = detail.Bounds.Truncated || assignCapped || findingCapped || eventCapped
	return view, nil
}

func trimAssignments(in []Assignment, limit int) []Assignment {
	if len(in) > limit {
		return in[:limit]
	}
	return in
}

func trimEvents(in []Event, limit int) []Event {
	if len(in) > limit {
		return in[:limit]
	}
	return in
}

func uniqueAssignments(in []Assignment, limit int) ([]Assignment, bool) {
	out := []Assignment{}
	seen := map[string]bool{}
	capped := false
	for _, item := range in {
		if item.ID == "" || seen[item.ID] {
			continue
		}
		if len(out) >= limit {
			capped = true
			break
		}
		seen[item.ID] = true
		out = append(out, item)
	}
	return out, capped
}

func uniqueFindings(in []Finding, limit int) ([]Finding, bool) {
	out := []Finding{}
	seen := map[string]bool{}
	capped := false
	for _, item := range in {
		if item.ID == "" || seen[item.ID] {
			continue
		}
		if len(out) >= limit {
			capped = true
			break
		}
		seen[item.ID] = true
		out = append(out, item)
	}
	return out, capped
}

func uniqueEvents(in []Event, limit int) ([]Event, bool) {
	out := []Event{}
	seen := map[string]bool{}
	capped := false
	for _, item := range in {
		if item.ID == "" || seen[item.ID] {
			continue
		}
		if len(out) >= limit {
			capped = true
			break
		}
		seen[item.ID] = true
		out = append(out, item)
	}
	return out, capped
}
