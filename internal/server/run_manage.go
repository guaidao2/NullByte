package server

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/guaidao2/nullbyte/internal/store"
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
	run, err := s.store.GetRun(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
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
	// Remove only a per-run workspace for an isolated run. A legacy run has no
	// per-run directory; a shared root is never touched. Failure here must not
	// resurrect a run whose database rows are already gone, so it is logged.
	if run.WorkspaceIsolated {
		if err := timeline.RemoveRunWorkspace(s.Config().Workspace, id); err != nil {
			log.Printf("run %s: workspace cleanup: %v", id, err)
		}
	} else {
		log.Printf("run %s: legacy shared workspace left untouched", id)
	}
	if err := timeline.RemoveRunArchive(s.Config().DataDir, id); err != nil {
		log.Printf("run %s: archive cleanup: %v", id, err)
	}
	s.hub.Broadcast(id, map[string]any{"type": "run.deleted", "runId": id})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (s *Server) handleExportRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	scope := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scope")))
	if scope == "" {
		scope = "timeline"
	}
	if scope != "timeline" && scope != "full" {
		writeErr(w, http.StatusBadRequest, errors.New("scope 只能是 timeline 或 full"))
		return
	}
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
	if scope == "timeline" {
		// The default export stays byte-compatible with the historical shape:
		// no team messages, no private evidence, no archive.
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"nullbyte-%s.json\"", run.ID))
		writeJSON(w, http.StatusOK, map[string]any{
			"run": run, "goal": goalValue, "events": events, "findings": findings,
			"assignments": assignments, "exportedAt": time.Now().UTC().Format(time.RFC3339),
		})
		return
	}
	// A full export is a forensic bundle. It is only meaningful when the run
	// opted into the raw session archive at creation time.
	if !run.SessionArchive {
		writeErr(w, http.StatusConflict, errors.New("该 run 未启用完整会话归档；请用 scope=timeline 导出主时间线"))
		return
	}
	// Full exports contain unredacted model/tool exchanges, private chat and
	// private evidence. Anonymous access is only acceptable from loopback; once
	// the operator enables the login account, a valid session is required.
	allowed, status, reason := s.fullExportAllowed(r)
	if !allowed {
		s.recordExportAudit(run.ID, "deny", reason)
		writeErr(w, status, errors.New(reason))
		return
	}
	// A running run cannot produce a consistent snapshot: DB rows and archive
	// lines would come from different instants. Return 409; the default
	// timeline export (`scope=timeline`) still works while running.
	if s.running(run.ID) {
		s.recordExportAudit(run.ID, "deny", "run is running")
		writeErr(w, http.StatusConflict, errors.New("run 正在执行，完整导出会得到不一致快照；请先停止 run 再导出"))
		return
	}
	unlock, ok := s.runMu.TryLock(run.ID)
	if !ok {
		s.recordExportAudit(run.ID, "deny", "run is starting")
		writeErr(w, http.StatusConflict, errors.New("run 正在启动，稍后再导出完整归档"))
		return
	}
	defer unlock()
	if s.running(run.ID) {
		s.recordExportAudit(run.ID, "deny", "run is running")
		writeErr(w, http.StatusConflict, errors.New("run 正在执行，请先停止 run 再导出"))
		return
	}
	s.recordExportAudit(run.ID, "allow", "full export")

	messages, err := tstore.Messages(r.Context(), run.ID, timeline.MessageFilter{})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	privateEvidence, err := tstore.AllPrivateEvidence(r.Context(), run.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	subEvents, subTruncated, err := tstore.ExportSubEvents(r.Context(), run.ID, 0)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	trust, err := tstore.TrustTable(r.Context(), run.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	deliveries, err := tstore.Deliveries(r.Context(), run.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	genesis, err := tstore.GenesisHash(r.Context(), run.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	meta, err := tstore.RunMeta(r.Context(), run.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	brief, err := tstore.BriefOrEmpty(r.Context(), run.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	checkpoint, err := tstore.CheckpointOrEmpty(r.Context(), run.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// The archive lives in the server-owned data directory, outside every
	// worker workspace. The DB copy of the manifest preserves what should
	// exist even if the directory is deleted/truncated: a damaged archive is
	// reported as partial/missing, never as a failed bundle.
	archiveDir := timeline.SessionArchiveDir(s.Config().DataDir, run.ID)
	var dbManifest *timeline.ArchiveManifest
	if archiveDir != "" {
		if manifest, ok, manifestErr := tstore.ArchiveManifest(run.ID); manifestErr == nil && ok {
			dbManifest = &manifest
		}
	}
	archive, _ := timeline.ReadSessionArchiveWithManifest(archiveDir, dbManifest)
	// 0a runs keep their old in-workspace archive exactly where it was. It is
	// shown as a separate, read-only, never-verified section and never merged
	// into the hash-chained `sessions` list.
	var legacy timeline.LegacyArchive
	if run.LegacyArchive {
		legacy = timeline.ReadLegacySessionArchive(s.Config().Workspace, run.ID)
	}
	archiveVerified := archive.Verified && !legacy.Present
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"nullbyte-%s-full.json\"", run.ID))
	writeJSON(w, http.StatusOK, map[string]any{
		"scope": "full",
		// DB is the primary data: run/goal/events/findings/assignments plus the
		// team war room, private evidence, the subtimeline and the hash anchor.
		// Workspace files, attachments and generated artifacts are deliberately
		// not part of this bundle. The archive section may be partial/missing
		// while this primary data stays complete.
		"run": run, "goal": goalValue, "events": events, "findings": findings,
		"assignments":  assignments,
		"teamMessages": messages, "privateEvidence": privateEvidence,
		"subtimeline": subEvents, "subtimelineTruncated": subTruncated,
		"genesis": genesis, "timelineMeta": meta,
		"teamTrust": trust, "teamDeliveries": deliveries,
		"brief": brief, "checkpoint": checkpoint,
		"sessions":           archive.Files,
		"archiveStatus":      archive.Status,
		"archiveVerified":    archiveVerified,
		"archiveError":       archive.VerificationError,
		"missingFiles":       archive.MissingFiles,
		"truncatedFiles":     archive.TruncatedFiles,
		"archiveTruncated":   archive.Truncated,
		"archiveLimitReason": archive.LimitReason,
		// Legacy files are preserved read-only; they are not hash-verified.
		"legacyArchive": legacy,
		// The archive location is reported relative to the data dir for
		// provenance; an absolute server path is not leaked into the bundle.
		"sessionArchive": map[string]any{
			"enabled": true, "dir": "archives/" + run.ID,
			"files": len(archive.Files), "rawFiles": len(archive.RawFiles),
			"raw": archive.RawFiles, "status": archive.Status,
		},
		// The export runs after the run stopped, so this is a stable snapshot.
		"snapshot": map[string]any{
			"exportedAt": time.Now().UTC().Format(time.RFC3339),
			"runStatus":  run.Status, "running": false,
		},
		"exportedAt": time.Now().UTC().Format(time.RFC3339),
	})
}

// fullExportAllowed applies the sensitive-export gate. A local reverse proxy or
// SSH tunnel also connects from loopback, so connection source alone is not
// authentication: by default the login account must be enabled and a valid
// session presented. An operator can explicitly opt into loopback-only exports
// with fullExportAllowLoopback.
func (s *Server) fullExportAllowed(r *http.Request) (bool, int, string) {
	cfg := s.Config()
	if cfg.Auth.Enabled {
		if s.validSession(r) {
			return true, http.StatusOK, ""
		}
		return false, http.StatusUnauthorized, "完整导出需要登录"
	}
	if !cfg.FullExportAllowLoopback {
		return false, http.StatusForbidden,
			"完整导出默认必须启用登录；若确实只在本机使用，请显式开启 fullExportAllowLoopback"
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	ip := net.ParseIP(host)
	if err != nil || ip == nil || !ip.IsLoopback() {
		return false, http.StatusForbidden,
			"完整导出 loopback 模式仍只接受本机连接"
	}
	// A forwarding header means this request arrived through a proxy even
	// though the immediate peer is loopback; refuse the loopback shortcut.
	for _, header := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP"} {
		if strings.TrimSpace(r.Header.Get(header)) != "" {
			return false, http.StatusForbidden,
				"请求来自代理转发，loopback 模式不能确认客户端身份；请启用登录"
		}
	}
	return true, http.StatusOK, ""
}

func (s *Server) recordExportAudit(runID, action, reason string) {
	if err := s.store.AddAudit(store.AuditEntry{
		RunID: runID, Tool: "export_full", Action: action, Reason: reason,
	}); err != nil {
		log.Printf("run %s: record full export audit: %v", runID, err)
	}
}
