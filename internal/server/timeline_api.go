package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/guaidao2/nullbyte/internal/agent"
	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

// timelineSnapshotLimit caps how many events/findings one snapshot GET returns.
const timelineSnapshotLimit = 500

// timelineStore returns the process-wide timeline Store, creating it (and its
// schema) once. Caching it keeps a snapshot GET from re-running schema DDL on
// every request.
func (s *Server) timelineStore() (*timeline.Store, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tstore != nil {
		return s.tstore, nil
	}
	tstore, err := timeline.New(s.store)
	if err != nil {
		return nil, err
	}
	tstore.SetSubEventRetention(s.cfg.Runtime.TimelineSubEventRetention)
	// Team messages are a side table; push each newly appended one to the
	// console over the existing per-run hub. Private messages are included for
	// the authenticated human console only; the planner never reads this frame.
	tstore.OnMessage = func(message timeline.Message) {
		s.hub.Broadcast(message.RunID, map[string]any{
			"type": "team.message", "runId": message.RunID, "message": message,
		})
	}
	s.tstore = tstore
	return tstore, nil
}

func (s *Server) handleTimelineSnapshot(w http.ResponseWriter, r *http.Request) {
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
	// A snapshot GET must not write. The goal/origin are seeded by the first
	// /timeline/run (and by the CLI), so a read-only fallback is enough here;
	// otherwise a prefetch or proxy would create timeline records.
	goal, err := s.timelineGoalForRead(r.Context(), tstore, run)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// One raw scan verifies the full chain; only the display window is stamped.
	// This avoids the old double List(500)+full-List path and its N/20 finding
	// queries while keeping hash verification independent of display markers.
	events, chainErr, err := tstore.SnapshotEvents(r.Context(), run.ID, timelineSnapshotLimit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	findings, err := tstore.Findings(r.Context(), run.ID, timelineSnapshotLimit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	assignments, err := tstore.Assignments(r.Context(), run.ID, "")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Verify the run's hash chain (and its genesis anchor) on the same load
	// path the console uses. A mismatch is reported as a response field, not a
	// 500: the run is still readable, but the console/operator must see that
	// the stored timeline is no longer self-consistent.
	hashMismatch := chainErr != nil
	hashError := ""
	if chainErr != nil {
		hashError = chainErr.Error()
		log.Printf("timeline: run %s hash chain mismatch: %v", run.ID, chainErr)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"goal": goal, "events": timeline.DisplayEvents(events), "findings": findings, "assignments": assignments,
		"hashMismatch": hashMismatch, "hashError": hashError,
	})
}

func (s *Server) timelineWorker(run store.Run, provider llm.Provider, model string, gate agent.Gate) (timeline.Worker, error) {
	if s.workerFactory != nil {
		return s.workerFactory(run, provider, model, gate), nil
	}
	// Every assignment runs in its own child process: the tool loop of one
	// worker can never share memory, a panic or a deadline with this server.
	cfg := s.Config()
	// The child's cwd and file-tool root point at this run's own workspace, so
	// two concurrent runs cannot read or overwrite each other's files. An
	// isolated run whose directory disappeared is an error, never a silent
	// fallback to the shared legacy root.
	workspace, err := timeline.WorkspaceForRun(cfg.Workspace, run.ID, run.WorkspaceIsolated)
	if err != nil {
		return nil, err
	}
	worker := &timeline.ProcessWorker{
		ConfigPath: config.Path(), DataDir: cfg.DataDir, Workspace: workspace,
		Dir: workspace, WorkerID: "api-worker", Timeout: cfg.Runtime.WorkerHardTimeout(),
		ConcludeSteps: cfg.Runtime.TimelineConcludeSteps,
	}
	if run.SessionArchive {
		archiveDir := timeline.SessionArchiveDir(cfg.DataDir, run.ID)
		if archiveDir == "" {
			return nil, fmt.Errorf("timeline: unsafe run id for session archive")
		}
		// The parent owns the archive; the child only writes its scratch side
		// channel, never this path.
		worker.ArchiveDir = archiveDir
	}
	return worker, nil
}

// timelineTeamConfig converts the runtime knobs into the war-room policy.
func timelineTeamConfig(runtimeCfg config.RuntimeConfig) timeline.TeamConfig {
	team := timeline.TeamConfig{
		Enabled:         runtimeCfg.TeamOpsEnabled(),
		BroadcastBudget: runtimeCfg.TeamBroadcastBudget,
		WarRoomLimit:    runtimeCfg.TeamWarRoomLimit,
		InboxInterval:   time.Duration(runtimeCfg.TeamInboxIntervalMS) * time.Millisecond,
		MaxPostRunes:    runtimeCfg.TeamPostMaxRunes,
	}
	if runtimeCfg.TeamIdleReportSeconds > 0 {
		team.IdleReportAfter = time.Duration(runtimeCfg.TeamIdleReportSeconds) * time.Second
	}
	return team
}

func (s *Server) handleTimelineRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	provider, model, ok := s.providerFor(run)
	if !ok {
		writeErr(w, http.StatusConflict, errNotConfigured)
		return
	}
	tstore, err := s.timelineStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	// A second caller gets a conflict immediately, never a blocked request.
	unlock, ok := s.runMu.TryLock(run.ID)
	if !ok {
		writeErr(w, http.StatusConflict, errors.New("timeline run already in progress"))
		return
	}
	defer unlock()

	runCtx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	s.runCancels.Store(run.ID, cancel)
	defer s.runCancels.Delete(run.ID)
	stopBatch := &atomic.Bool{}
	s.batchStops.Store(run.ID, stopBatch)
	defer s.batchStops.Delete(run.ID)

	runtimeCfg := s.Config().Runtime
	wallTimedOut := false
	if runtimeCfg.TimelineRunWallSeconds > 0 {
		var cancelWall context.CancelFunc
		runCtx, cancelWall = context.WithTimeout(runCtx,
			time.Duration(runtimeCfg.TimelineRunWallSeconds)*time.Second)
		defer cancelWall()
	}

	if _, err := timeline.EnsureGoalForRun(runCtx, tstore, run); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var gate agent.Gate
	if s.gate != nil {
		gate = s.gate
	} else {
		gate = agent.AllowAll{}
	}

	// A competition/forensics run records its planner exchanges in the
	// server-owned data/archives/<runID> directory. This is the only place the
	// flag is read: when it is off nothing is constructed and no directory is
	// created. The worker never receives this path.
	var plannerArchive agent.Archive
	if run.SessionArchive {
		archiveDir := timeline.SessionArchiveDir(s.Config().DataDir, run.ID)
		if archiveDir == "" {
			writeErr(w, http.StatusInternalServerError, errors.New("unsafe run id for session archive"))
			return
		}
		sessionArchive, aerr := timeline.NewSessionArchive(
			filepath.Join(archiveDir, timeline.SessionArchiveFile))
		if aerr != nil {
			writeErr(w, http.StatusInternalServerError, aerr)
			return
		}
		plannerArchive = sessionArchive
	}

	var planner timeline.Planner
	if s.plannerFactory != nil {
		planner = s.plannerFactory(run, provider, model)
	} else {
		// The planner reads the timeline on demand through the bounded tool.
		// 0 keeps "no wall clock"; every other value is the read-loop limit.
		planner = &timeline.LLMPlanner{
			Provider: provider, Model: model,
			Runtime: runtimeCfg,
			Store:   tstore, ReadBudget: runtimeCfg.PlannerReadBudget(),
			Archive: plannerArchive,
		}
	}
	var worker timeline.Worker
	if s.workerFactory != nil {
		worker = s.workerFactory(run, provider, model, gate)
	} else {
		var werr error
		worker, werr = s.timelineWorker(run, provider, model, gate)
		if werr != nil {
			writeErr(w, http.StatusInternalServerError, werr)
			return
		}
	}

	teamCfg := timelineTeamConfig(runtimeCfg)
	orchestrator := &timeline.Orchestrator{
		Store: tstore, Planner: planner,
		MaxAssignments: runtimeCfg.TimelineAssignments, MaxEvents: runtimeCfg.TimelineEvents,
		Team: teamCfg,
	}
	softBudget := runtimeCfg.AssignmentSoftBudget()
	bootstrapBudget := runtimeCfg.BootstrapSoftBudget()
	workers := &timeline.WorkerService{
		Store: tstore, Worker: worker, MaxEvents: runtimeCfg.TimelineEvents, Team: teamCfg,
		SoftBudget: softBudget, BootstrapBudget: bootstrapBudget,
		Secrets: s.Config().OperatorSecrets(),
		OnSubEvent: func(event timeline.SubEvent) {
			s.hub.Broadcast(run.ID, map[string]any{
				"type": "subtimeline.event", "runId": run.ID, "event": event,
			})
		},
		OnEvent: func(event timeline.Event) {
			s.onTimelineEvent(run.ID, event)
		},
	}
	service := &timeline.Service{
		Store: tstore, Orchestrator: orchestrator, Workers: workers,
		MaxWorkers:                runtimeCfg.TimelineWorkers,
		DisableInitialExploration: runtimeCfg.TimelineBootstrapSeconds <= 0,
		BootstrapBudget:           bootstrapBudget,
		BatchStopped:              stopBatch.Load,
		BatchFailureLimit:         runtimeCfg.TimelineBatchFailureLimit,
	}

	// Keep the stored run status in step with the timeline: active while it can
	// still make progress, achieved once the goal closes.
	if goal, gerr := tstore.Goal(runCtx, run.ID); gerr == nil && goal.Status != timeline.GoalAchieved {
		_ = s.store.UpdateRunStatus(run.ID, "active")
	}

	s.runs.begin(run.ID)
	defer s.runs.end(run.ID)
	s.timelineRuns.Store(run.ID, service)
	defer s.timelineRuns.Delete(run.ID)
	plans, ran, err := service.Run(runCtx, run.ID, "api-worker")
	if plannerArchive != nil {
		if sessionArchive, ok := plannerArchive.(*timeline.SessionArchive); ok && sessionArchive.Err() != nil {
			log.Printf("timeline: run %s archive: %v", run.ID, sessionArchive.Err())
			_ = s.store.PauseRunIfActive(run.ID, store.PauseReasonError)
			_, _ = tstore.Append(context.WithoutCancel(runCtx), timeline.Event{
				RunID: run.ID, Actor: "orchestrator", Kind: timeline.EventArchiveError,
				Summary: "取证归档写入失败，run 已暂停",
				Body:    sessionArchive.Err().Error(),
			})
		}
	}
	wallTimedOut = runtimeCfg.TimelineRunWallSeconds > 0 &&
		errors.Is(runCtx.Err(), context.DeadlineExceeded)
	if wallTimedOut {
		_ = s.store.PauseRunIfActive(run.ID, store.PauseReasonTimeout)
		_, _ = tstore.Append(context.WithoutCancel(runCtx), timeline.Event{
			RunID: run.ID, Actor: "orchestrator", Kind: timeline.EventRunStalled,
			Summary: "run wall clock exceeded",
			Body:    fmt.Sprintf("run exceeded %ds; paused instead of leaving a phantom active run", runtimeCfg.TimelineRunWallSeconds),
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"plans": plans, "ran": ran, "timedOut": true,
		})
		return
	}
	if err != nil {
		if runCtx.Err() != nil {
			s.pauseRunIfActive(run.ID)
			writeJSON(w, http.StatusOK, map[string]any{"canceled": true, "plans": plans, "ran": ran})
			return
		}
		// A failed run must not be left looking active in the UI. The planner
		// read window (and any other step error) is recoverable: the caller
		// gets an explicit error, and the run is paused so it can be resumed
		// without waiting for a restart.
		_ = s.store.PauseRunIfActive(run.ID, store.PauseReasonError)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if runCtx.Err() != nil {
		s.pauseRunIfActive(run.ID)
		writeJSON(w, http.StatusOK, map[string]any{"canceled": true, "plans": plans, "ran": ran})
		return
	}
	paused := stopBatch.Load()
	goal, _ := tstore.Goal(runCtx, run.ID)
	if goal.Status == timeline.GoalAchieved {
		_, _ = s.store.MarkRunAchievedIfActive(run.ID)
	} else if paused {
		// A commander stopped the batch. Leave the run resumable instead of
		// marking it stalled, and do not touch the in-flight assignments.
	} else if state, serr := tstore.PlanState(runCtx, run.ID); serr == nil && (state.OpenAssignments == 0 || strings.TrimSpace(service.LastStall) != "") {
		// Nothing left to claim while the goal is still open: the run is no
		// longer running. Persist that instead of leaving a phantom active run
		// that only clears on the next restart.
		if marked, _ := s.store.MarkRunStalledIfActive(run.ID); marked {
			body := strings.TrimSpace(service.LastStall)
			if body == "" {
				body = "no claimable work and the goal is still open"
			}
			_, _ = tstore.Append(runCtx, timeline.Event{
				RunID: run.ID, Actor: "orchestrator", Kind: timeline.EventRunStalled,
				Summary: "run stalled", Body: body,
			})
		}
	}
	flags, _ := tstore.CapturedFlags(runCtx, run.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"plans": plans, "ran": ran, "goal": goal, "paused": paused,
		// extractedFlags are display-only strings pulled from this run's raw
		// EventEvidence bodies. They are not proof and do not affect finding
		// verification; a human still has to confirm them on the platform.
		"extractedFlags": flags,
		"flagsNote":      "extracted from this run's EventEvidence bodies for display; not proof",
	})
}

// onTimelineEvent forwards a timeline event to the console and, for a goal
// candidate, wakes the run's planner immediately. The candidate is only a
// decision signal: the planner still decides whether the goal is achieved.
func (s *Server) onTimelineEvent(runID string, event timeline.Event) {
	s.hub.Broadcast(runID, map[string]any{
		"type": "timeline.event", "runId": runID, "event": event,
	})
	if event.Kind != timeline.EventGoalCandidate {
		return
	}
	active, ok := s.timelineRuns.Load(runID)
	if !ok {
		return // the run is not currently being scheduled; nothing to wake
	}
	service, ok := active.(*timeline.Service)
	if !ok || service == nil {
		return
	}
	service.Wake(runID)
}

func (s *Server) handleTimelineHint(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text   string `json:"text"`
		Target string `json:"target"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	text := timeline.CleanInlineText(req.Text)
	if text == "" {
		writeErr(w, http.StatusBadRequest, errors.New("hint text is required"))
		return
	}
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
	title := text
	if runes := []rune(title); len(runes) > 120 {
		title = string(runes[:120]) + "…"
	}
	finding, err := tstore.AddFinding(r.Context(), timeline.Finding{
		RunID: run.ID, Actor: "human", Kind: timeline.FindingHint,
		Title: title, Target: strings.TrimSpace(req.Target), Body: text,
		Status: timeline.StatusOpen,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Push the same guidance into the live team channel so a worker that is
	// already running sees it on its next inbox drain, not only the next
	// assignment. The finding above remains the durable copy.
	message, broadcastErr := tstore.PostMessage(r.Context(), timeline.Message{
		RunID: run.ID, Actor: "human", Kind: timeline.TeamPostHint,
		Visibility: timeline.VisibilityBroadcast,
		Text:       timeline.HintBroadcastText(text),
	})
	if broadcastErr != nil {
		log.Printf("timeline: broadcast hint for run %s: %v", run.ID, broadcastErr)
	}
	// Wake a running scheduler so the planner re-reads this hint immediately.
	// Only the planner is scheduled here; in-flight workers are untouched and
	// new assignments wait for the next claim round.
	if active, ok := s.timelineRuns.Load(run.ID); ok {
		if service, ok := active.(*timeline.Service); ok {
			service.Wake(run.ID)
		}
	}
	payload := map[string]any{"finding": finding}
	if broadcastErr == nil {
		payload["message"] = message
	} else {
		payload["broadcastError"] = broadcastErr.Error()
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleTimelineCancel(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	if _, err := s.store.GetRun(runID); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if cancel, ok := s.runCancels.Load(runID); ok {
		cancel.(context.CancelFunc)()
	}
	tstore, err := s.timelineStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	failed, err := tstore.CancelRun(r.Context(), runID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	_ = s.store.PauseRunIfActive(runID, store.PauseReasonUserStop)
	s.hub.Broadcast(runID, map[string]any{"type": "timeline.canceled", "runId": runID, "canceled": failed})
	writeJSON(w, http.StatusOK, map[string]any{"canceled": failed})
}

func (s *Server) pauseRunIfActive(runID string) {
	_ = s.store.PauseRunIfActive(runID, store.PauseReasonUserStop)
}

func (s *Server) handleTimelinePauseBatch(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	if _, err := s.store.GetRun(runID); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	value, ok := s.batchStops.Load(runID)
	if !ok {
		writeErr(w, http.StatusConflict, errors.New("run is not active"))
		return
	}
	value.(*atomic.Bool).Store(true)
	s.hub.Broadcast(runID, map[string]any{"type": "timeline.batch_paused", "runId": runID})
	writeJSON(w, http.StatusOK, map[string]any{"paused": true})
}

// handleTimelineSubtimeline returns one assignment's retained tool console. It
// is intentionally a separate endpoint: the main timeline snapshot and the
// planner input never include these rows.
func (s *Server) handleTimelineSubtimeline(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	assignmentID := strings.TrimSpace(r.PathValue("assignmentId"))
	if assignmentID == "" {
		writeErr(w, http.StatusBadRequest, errors.New("assignment id is required"))
		return
	}
	tstore, err := s.timelineStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	limit := queryInt(r, "last", 20)
	events, err := tstore.SubEvents(r.Context(), run.ID, assignmentID, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	total, err := tstore.SubEventCount(r.Context(), run.ID, assignmentID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"events": events, "assignmentId": assignmentID,
		"retention": tstore.SubEventRetention(), "total": total,
		"returned": len(events), "truncated": total > len(events),
	})
}

func (s *Server) handleTimelineReopen(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	tstore, err := s.timelineStore()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	goal, err := tstore.ReopenGoal(r.Context(), r.PathValue("id"), "human", req.Reason)
	if err != nil {
		switch {
		case errors.Is(err, timeline.ErrNotFound):
			writeErr(w, http.StatusNotFound, err)
		case errors.Is(err, timeline.ErrInvalid):
			writeErr(w, http.StatusBadRequest, err)
		case errors.Is(err, timeline.ErrConflict):
			writeErr(w, http.StatusConflict, err)
		default:
			writeErr(w, http.StatusInternalServerError, err)
		}
		return
	}
	// Reopening a goal only reopens the goal. The run stays in its current
	// status: marking it active here without starting Service.Run created a
	// phantom active run with no planner and no worker. The caller decides
	// whether to start the run; handleTimelineRun flips the run to active when
	// it actually starts.
	writeJSON(w, http.StatusOK, map[string]any{"goal": goal})
}
