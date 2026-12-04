package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

// Bounded console reads for the chronology view. These endpoints are read-only
// and never change timeline semantics: they are projections over the same
// append-only rows. See docs/CONSOLE_UI.md for the contract.

// timelineGoalForRead returns the run's goal. For a run whose goal has not been
// seeded yet (a read happens before the first /timeline/run) it synthesizes the
// same read-only fallback the snapshot endpoint uses, so no GET ever writes.
func (s *Server) timelineGoalForRead(ctx context.Context, tstore *timeline.Store, run store.Run) (timeline.Goal, error) {
	goal, err := tstore.Goal(ctx, run.ID)
	if err == nil {
		return goal, nil
	}
	if !errors.Is(err, timeline.ErrNotFound) {
		return timeline.Goal{}, err
	}
	description := strings.TrimSpace(run.Objective)
	if description == "" {
		description = strings.TrimSpace(run.Title)
	}
	if description == "" {
		description = strings.TrimSpace(run.Target)
	}
	return timeline.Goal{RunID: run.ID, Description: description, Status: timeline.GoalOpen}, nil
}

func (s *Server) handleTimelineOverview(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	tstore, err := s.timelineStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	goal, err := s.timelineGoalForRead(r.Context(), tstore, run)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	overview, err := tstore.Overview(r.Context(), run.ID, goal,
		queryInt(r, "events", timeline.DefaultOverviewEvents))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

func (s *Server) handleTimelineFrontier(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	tstore, err := s.timelineStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	frontier, err := tstore.Frontier(r.Context(), run.ID,
		queryInt(r, "assignments", timeline.DefaultFrontierAssign),
		queryInt(r, "findings", timeline.DefaultFrontierFindings))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, frontier)
}

// handleTimelineSearch returns one capped page of matching events and findings.
// Exact totals are included so the client can show a truncation hint.
func (s *Server) handleTimelineSearch(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	tstore, err := s.timelineStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	query := r.URL.Query()
	result, err := tstore.SearchTimeline(r.Context(), run.ID, timeline.SearchQuery{
		Text:   strings.TrimSpace(query.Get("q")),
		Kind:   strings.TrimSpace(query.Get("kind")),
		Actor:  strings.TrimSpace(query.Get("actor")),
		Status: strings.TrimSpace(query.Get("status")),
		Type:   strings.TrimSpace(query.Get("type")),
		Limit:  queryInt(r, "limit", timeline.DefaultSearchLimit),
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	for i := range result.Items {
		if result.Items[i].Event != nil {
			event := timeline.DisplayEvent(*result.Items[i].Event)
			result.Items[i].Event = &event
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// handleTimelineGet returns one record plus its immediate, bounded
// neighbourhood. It replaces the old "find it in the 500-row snapshot" lookup.
func (s *Server) handleTimelineGet(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	tstore, err := s.timelineStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	recordType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, errors.New("id is required"))
		return
	}
	switch recordType {
	case "event":
		event, err := tstore.EventByID(r.Context(), run.ID, id)
		if err != nil {
			writeTimelineLookupError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.eventDetail(r.Context(), tstore, run.ID, event))
	case "finding":
		finding, err := tstore.FindingByID(r.Context(), run.ID, id)
		if err != nil {
			writeTimelineLookupError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.findingDetail(r.Context(), tstore, run.ID, finding))
	case "assignment":
		assignment, err := tstore.AssignmentByID(r.Context(), run.ID, id)
		if err != nil {
			writeTimelineLookupError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.assignmentDetail(r.Context(), tstore, run.ID, assignment))
	default:
		writeErr(w, http.StatusBadRequest, errors.New("type must be event, finding or assignment"))
	}
}

func writeTimelineLookupError(w http.ResponseWriter, err error) {
	if errors.Is(err, timeline.ErrNotFound) {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeErr(w, http.StatusInternalServerError, err)
}

func (s *Server) eventDetail(ctx context.Context, tstore *timeline.Store, runID string, event timeline.Event) map[string]any {
	event = timeline.DisplayEvent(event)
	payload := map[string]any{
		"type": "event", "event": event,
		"evidence": []timeline.Event{},
		"related":  []timeline.Event{},
	}
	var finding *timeline.Finding
	if event.FindingID != "" {
		if item, err := tstore.FindingByID(ctx, runID, event.FindingID); err == nil {
			finding = &item
		}
	}
	if finding != nil {
		payload["finding"] = finding
	}
	evidence, err := tstore.EventsByIDs(ctx, runID, event.EvidenceIDs, timeline.MaxDetailLinks)
	if err != nil {
		payload["error"] = err.Error()
	} else {
		payload["evidence"] = timeline.DisplayEvents(evidence)
	}
	related, err := tstore.EventsReferencingEvidence(ctx, runID, event.ID, timeline.MaxDetailLinks)
	if err != nil {
		payload["error"] = err.Error()
	} else {
		payload["related"] = timeline.DisplayEvents(related)
	}
	if finding != nil && finding.SourceAssignmentID != "" {
		if assignment, err := tstore.AssignmentByID(ctx, runID, finding.SourceAssignmentID); err == nil {
			payload["sourceAssignment"] = assignment
			if events, err := tstore.EventsForAssignment(ctx, runID, assignment.ID, timeline.MaxDetailLinks); err == nil {
				payload["assignmentEvents"] = timeline.DisplayEvents(events)
			}
		}
	}
	payload["bounds"] = map[string]any{
		"linkLimit":         timeline.MaxDetailLinks,
		"evidenceTruncated": len(event.EvidenceIDs) > len(evidence),
		"relatedCapped":     len(related) >= timeline.MaxDetailLinks,
	}
	return payload
}

func (s *Server) findingDetail(ctx context.Context, tstore *timeline.Store, runID string, finding timeline.Finding) map[string]any {
	payload := map[string]any{
		"type": "finding", "finding": finding,
		"dependents": []timeline.Assignment{},
		"evidence":   []timeline.Event{},
		"provenance": []timeline.Event{},
	}
	if finding.SourceAssignmentID != "" {
		if assignment, err := tstore.AssignmentByID(ctx, runID, finding.SourceAssignmentID); err == nil {
			payload["sourceAssignment"] = assignment
			if events, err := tstore.EventsForAssignment(ctx, runID, assignment.ID, timeline.MaxDetailLinks); err == nil {
				payload["assignmentEvents"] = events
			}
			if meta := subtimelineMeta(ctx, tstore, runID, assignment.ID); meta != nil {
				payload["subtimeline"] = meta
			}
		}
	}
	dependents, err := tstore.AssignmentsUsingFinding(ctx, runID, finding.ID)
	if err == nil {
		payload["dependents"] = dependents
	}
	evidence, err := tstore.EventsByIDs(ctx, runID, finding.EvidenceIDs, timeline.MaxDetailLinks)
	if err == nil {
		payload["evidence"] = timeline.DisplayEvents(evidence)
	}
	provenance, err := tstore.EventsForFinding(ctx, runID, finding.ID, timeline.MaxDetailLinks)
	if err == nil {
		payload["provenance"] = timeline.DisplayEvents(provenance)
	}
	payload["bounds"] = map[string]any{
		"linkLimit":         timeline.MaxDetailLinks,
		"evidenceTruncated": len(finding.EvidenceIDs) > len(evidence),
		"dependentsCapped":  len(dependents) >= timeline.MaxDetailLinks,
	}
	return payload
}

func (s *Server) assignmentDetail(ctx context.Context, tstore *timeline.Store, runID string, assignment timeline.Assignment) map[string]any {
	payload := map[string]any{
		"type": "assignment", "assignment": assignment,
		"fromFindingsData": []timeline.Finding{},
	}
	from, err := tstore.FindingsByIDs(ctx, runID, assignment.FromFindings, timeline.MaxDetailLinks)
	if err == nil {
		payload["fromFindingsData"] = from
	}
	if assignment.ToFinding != "" {
		if finding, err := tstore.FindingByID(ctx, runID, assignment.ToFinding); err == nil {
			payload["toFindingData"] = finding
		}
	}
	if meta := subtimelineMeta(ctx, tstore, runID, assignment.ID); meta != nil {
		payload["subtimeline"] = meta
	}
	payload["bounds"] = map[string]any{
		"linkLimit":     timeline.MaxDetailLinks,
		"fromTruncated": len(assignment.FromFindings) > len(from),
	}
	return payload
}

func subtimelineMeta(ctx context.Context, tstore *timeline.Store, runID, assignmentID string) map[string]any {
	if strings.TrimSpace(assignmentID) == "" {
		return nil
	}
	total, err := tstore.SubEventCount(ctx, runID, assignmentID)
	if err != nil {
		return nil
	}
	return map[string]any{
		"assignmentId": assignmentID,
		"total":        total,
		"retention":    timeline.DefaultSubEventRetention,
	}
}
