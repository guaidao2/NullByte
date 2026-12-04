package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/guaidao2/nullbyte/internal/timeline"
)

var (
	errTeamScope     = errors.New("scope must be all, broadcast or private")
	errTeamIntelKind = errors.New("kinds must be a subset of attack_vector, patch, credential, dead_end, flag, ask")
)

// handleTeamMessages is a read-only bounded view of the append-only team
// message table. It does not create a goal, write an event, or feed the
// planner: private messages appear here for the human console only.
func (s *Server) handleTeamMessages(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	if _, err := s.store.GetRun(runID); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	tstore, err := s.timelineStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	query := r.URL.Query()
	scope := strings.ToLower(strings.TrimSpace(query.Get("scope")))
	switch scope {
	case "":
		scope = "all"
	case "all", timeline.VisibilityBroadcast, timeline.VisibilityPrivate:
	default:
		writeErr(w, http.StatusBadRequest, errTeamScope)
		return
	}
	intelKinds := []string{}
	if raw := strings.TrimSpace(query.Get("kinds")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			kind := strings.ToLower(strings.TrimSpace(part))
			if kind == "" {
				continue
			}
			if !timeline.ValidIntelKind(kind) {
				writeErr(w, http.StatusBadRequest, errTeamIntelKind)
				return
			}
			intelKinds = append(intelKinds, kind)
		}
	}
	limit := queryInt(r, "limit", timeline.DefaultTeamMessagesLimit)
	if limit > timeline.MaxTeamMessagesLimit {
		limit = timeline.MaxTeamMessagesLimit
	}
	if limit <= 0 {
		limit = timeline.DefaultTeamMessagesLimit
	}
	messages, total, err := tstore.TeamMessages(r.Context(), runID, timeline.TeamMessageQuery{
		Scope: scope, IntelKinds: intelKinds, Limit: limit,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Private raw observations are not timeline events, so the console resolves
	// them explicitly. This keeps the recipient-only table visible to the human
	// reviewer without ever exposing it to the planner or another worker.
	privateIDs := []string{}
	for _, message := range messages {
		if message.Scope != timeline.VisibilityPrivate {
			continue
		}
		privateIDs = append(privateIDs, message.EvidenceIDs...)
	}
	privateEvidence, _ := tstore.PrivateEvidenceForConsole(r.Context(), runID, privateIDs)
	writeJSON(w, http.StatusOK, map[string]any{
		"messages":        messages,
		"privateEvidence": privateEvidence,
		"total":           total,
		"returned":        len(messages),
		"limit":           limit,
		"truncated":       total > len(messages),
		"scope":           scope,
		"kinds":           intelKinds,
	})
}
