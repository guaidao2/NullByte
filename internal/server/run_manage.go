package server

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/guaidao2/nullbyte/internal/timeline"
)

func (s *Server) handleRenameRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Title string `json:"title"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("title 不能为空"))
		return
	}
	if err := s.store.RenameRun(id, req.Title); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	run, err := s.store.GetRun(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	s.hub.Broadcast(id, map[string]any{"type": "run.updated", "run": run})
	writeJSON(w, http.StatusOK, map[string]any{"run": run})
}

func (s *Server) handleDeleteRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	unlock, ok := s.runMu.TryLock(id)
	if !ok {
		writeErr(w, http.StatusConflict, errors.New("run 正在执行，先停止再删除"))
		return
	}
	defer unlock()
	if s.running(id) {
		writeErr(w, http.StatusConflict, errors.New("run 正在执行，先停止再删除"))
		return
	}
	if _, err := s.timelineStore(); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.store.DeleteRun(id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	s.hub.Broadcast(id, map[string]any{"type": "run.deleted", "runId": id})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (s *Server) handleExportRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.store.GetRun(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	tstore, err := s.timelineStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	goal, gerr := tstore.Goal(r.Context(), run.ID)
	if gerr != nil && !errors.Is(gerr, timeline.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, gerr)
		return
	}
	var goalValue any
	if gerr == nil {
		goalValue = goal
	}
	events, err := tstore.List(r.Context(), run.ID, timeline.Filter{})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	findings, err := tstore.Findings(r.Context(), run.ID, 0)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	assignments, err := tstore.Assignments(r.Context(), run.ID, "")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"nullbyte-%s.json\"", run.ID))
	writeJSON(w, http.StatusOK, map[string]any{
		"run": run, "goal": goalValue, "events": events, "findings": findings,
		"assignments": assignments, "exportedAt": time.Now().UTC().Format(time.RFC3339),
	})
}
