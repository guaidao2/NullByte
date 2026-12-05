package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

func createArchivedRun(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	status, body := request(t, ts, http.MethodPost, "/api/runs", map[string]any{
		"target": "chal.test", "objective": "forensic run", "goalMode": true, "sessionArchive": true,
	})
	if status != http.StatusCreated {
		t.Fatalf("create archived run = %d %s", status, body)
	}
	var created createdRun
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	return created.Run.ID
}

func writeArchivedPlanner(t *testing.T, srv *Server, runID string) {
	t.Helper()
	archiveDir := timeline.SessionArchiveDir(srv.Config().DataDir, runID)
	archive, err := timeline.NewSessionArchive(filepath.Join(archiveDir, timeline.SessionArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	archive.LLM("planner",
		llm.Request{Model: "m", System: "SYSTEM-EXPORT-MARKER"},
		llm.Response{Content: "ARCHIVE-EXPORT-MARKER"}, nil, time.Millisecond)
}

// With the explicit loopback opt-in absent, even a loopback full export is
// refused; a forwarding header defeats the loopback shortcut.
func TestFullExportDefaultRequiresAuthAndRejectsProxyHeaders(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	runID := createArchivedRun(t, ts)
	writeArchivedPlanner(t, srv, runID)

	srv.mu.Lock()
	srv.cfg.FullExportAllowLoopback = false
	srv.mu.Unlock()
	status, body := request(t, ts, http.MethodGet, "/api/runs/"+runID+"/export?scope=full", nil)
	if status != http.StatusForbidden {
		t.Fatalf("default full export = %d, want 403: %s", status, body)
	}
	if !strings.Contains(string(body), "fullExportAllowLoopback") {
		t.Fatalf("default full export error is not explicit: %s", body)
	}

	srv.mu.Lock()
	srv.cfg.FullExportAllowLoopback = true
	srv.mu.Unlock()
	req := httptest.NewRequest(http.MethodGet, "/api/runs/"+runID+"/export?scope=full", nil)
	req.Host = "127.0.0.1"
	req.RemoteAddr = "127.0.0.1:4567"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("proxied loopback full export = %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

// A missing archive never fails the full bundle: DB primary data is always
// returned and the archive is reported missing.
func TestFullExportMissingArchiveStillReturnsDatabase(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	runID := createArchivedRun(t, ts)
	writeArchivedPlanner(t, srv, runID)
	if err := os.RemoveAll(timeline.SessionArchiveDir(srv.Config().DataDir, runID)); err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, http.MethodGet, "/api/runs/"+runID+"/export?scope=full", nil)
	if status != http.StatusOK {
		t.Fatalf("missing-archive full export = %d, want 200: %s", status, body)
	}
	exported := string(body)
	for _, want := range []string{
		`"archiveStatus":"missing"`, `"archiveVerified":false`,
		`"run"`, `"events"`, `"findings"`, `"assignments"`,
		`"missingFiles":["planner.jsonl"]`,
	} {
		if !strings.Contains(exported, want) {
			t.Fatalf("missing-archive export missing %s: %s", want, exported)
		}
	}
}

// Deleting one assignment archive file reports that segment as missing while
// the rest of the bundle remains readable.
func TestFullExportPartialWhenAssignmentFileDeleted(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	runID := createArchivedRun(t, ts)
	writeArchivedPlanner(t, srv, runID)
	archiveDir := timeline.SessionArchiveDir(srv.Config().DataDir, runID)
	assignment, err := timeline.NewSessionArchive(filepath.Join(archiveDir, "assignment-doomed.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	assignment.Status("worker", "started", nil)
	if err := os.Remove(filepath.Join(archiveDir, "assignment-doomed.jsonl")); err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, http.MethodGet, "/api/runs/"+runID+"/export?scope=full", nil)
	if status != http.StatusOK {
		t.Fatalf("partial full export = %d, want 200: %s", status, body)
	}
	exported := string(body)
	for _, want := range []string{
		`"archiveStatus":"partial"`, `"archiveVerified":false`,
		`"missingFiles":["assignment-doomed.jsonl"]`, "ARCHIVE-EXPORT-MARKER",
	} {
		if !strings.Contains(exported, want) {
			t.Fatalf("partial export missing %s: %s", want, exported)
		}
	}
}

// A legacy run's shared-workspace directory is never deleted with the run.
func TestDeleteRunLeavesLegacySharedWorkspace(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	status, body := request(t, ts, http.MethodPost, "/api/runs", map[string]any{
		"target": "legacy.test", "objective": "legacy", "goalMode": true,
	})
	if status != http.StatusCreated {
		t.Fatalf("create run = %d %s", status, body)
	}
	var created createdRun
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	runID := created.Run.ID
	if err := srv.store.SetRunWorkspaceIsolated(runID, false); err != nil {
		t.Fatal(err)
	}
	sharedDir := filepath.Join(srv.Config().Workspace, runID)
	if err := os.MkdirAll(sharedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(sharedDir, "keep.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, body = request(t, ts, http.MethodDelete, "/api/runs/"+runID, nil)
	if status != http.StatusOK {
		t.Fatalf("delete legacy run = %d %s", status, body)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("legacy shared workspace was deleted: %v", err)
	}
	_ = os.RemoveAll(sharedDir)
}

// A 0a legacy archive is shown read-only and never merged into the verified
// sessions; the source file survives the export.
func TestFullExportIncludesLegacyArchiveReadOnly(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	runID := createArchivedRun(t, ts)
	if err := srv.store.SetRunLegacyArchive(runID, true); err != nil {
		t.Fatal(err)
	}
	legacyDir := filepath.Join(srv.Config().Workspace, runID, ".nullbyte", "sessions")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(legacyDir, "planner.jsonl")
	if err := os.WriteFile(legacyPath, []byte(`{"kind":"tool_result","output":"LEGACY-RAW-MARKER"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, http.MethodGet, "/api/runs/"+runID+"/export?scope=full", nil)
	if status != http.StatusOK {
		t.Fatalf("legacy full export = %d, want 200: %s", status, body)
	}
	exported := string(body)
	for _, want := range []string{
		`"legacyArchive"`, `"legacy":true`, `"verified":false`,
		"LEGACY-RAW-MARKER", `"archiveVerified":false`,
	} {
		if !strings.Contains(exported, want) {
			t.Fatalf("legacy export missing %s: %s", want, exported)
		}
	}
	if _, err := os.Stat(legacyPath); err != nil {
		t.Fatalf("legacy source was deleted: %v", err)
	}
	data, err := os.ReadFile(legacyPath)
	if err != nil || !strings.Contains(string(data), "LEGACY-RAW-MARKER") {
		t.Fatalf("legacy source was rewritten: %v %q", err, data)
	}
}

// The creation response itself must already carry the saved acceptance.
func TestCreateRunResponseCarriesAcceptance(t *testing.T) {
	_, _, ts := newTestServer(t, true)
	status, body := request(t, ts, http.MethodPost, "/api/runs", map[string]any{
		"target": "chal.test", "objective": "objective", "acceptance": "RESPONSE-ACCEPTANCE", "goalMode": true,
	})
	if status != http.StatusCreated {
		t.Fatalf("create run = %d %s", status, body)
	}
	var payload struct {
		Goal struct {
			Acceptance string `json:"acceptance"`
		} `json:"goal"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Goal.Acceptance != "RESPONSE-ACCEPTANCE" {
		t.Fatalf("creation response goal.acceptance = %q", payload.Goal.Acceptance)
	}
}

// Acceptance is persisted on the run and exported with the goal; an empty
// acceptance falls back to the objective.
func TestCreateRunAcceptanceFallsBackAndExports(t *testing.T) {
	_, _, ts := newTestServer(t, true)
	create := func(payload map[string]any) string {
		status, body := request(t, ts, http.MethodPost, "/api/runs", payload)
		if status != http.StatusCreated {
			t.Fatalf("create run = %d %s", status, body)
		}
		var created createdRun
		if err := json.Unmarshal(body, &created); err != nil {
			t.Fatal(err)
		}
		return created.Run.ID
	}
	customID := create(map[string]any{
		"target": "chal.test", "objective": "objective text", "acceptance": "CUSTOM-ACCEPTANCE", "goalMode": true,
	})
	fallbackID := create(map[string]any{
		"target": "chal.test", "objective": "FALLBACK-OBJECTIVE", "goalMode": true,
	})
	for _, tc := range []struct {
		id   string
		want string
	}{
		{customID, "CUSTOM-ACCEPTANCE"},
		{fallbackID, "FALLBACK-OBJECTIVE"},
	} {
		status, body := request(t, ts, http.MethodGet, "/api/runs/"+tc.id+"/export", nil)
		if status != http.StatusOK {
			t.Fatalf("timeline export = %d %s", status, body)
		}
		var payload struct {
			Goal struct {
				Acceptance string `json:"acceptance"`
			} `json:"goal"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Goal.Acceptance != tc.want {
			t.Fatalf("goal.acceptance = %q, want %q", payload.Goal.Acceptance, tc.want)
		}
	}
}

func TestFullExportRejectsAnonymousNonLoopback(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	runID := createArchivedRun(t, ts)
	writeArchivedPlanner(t, srv, runID)

	body := func(remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/runs/"+runID+"/export?scope=full", nil)
		req.Host = "127.0.0.1"
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := body("203.0.113.9:4567"); rec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback full export = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	audit, err := srv.store.ListAudit(runID, 10)
	if err != nil {
		t.Fatal(err)
	}
	foundDeny := false
	for _, entry := range audit {
		if entry.Tool == "export_full" && entry.Action == "deny" {
			foundDeny = true
		}
	}
	if !foundDeny {
		t.Fatalf("denied full export was not audited: %+v", audit)
	}
	if rec := body("127.0.0.1:4567"); rec.Code != http.StatusOK {
		t.Fatalf("loopback full export = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	audit, err = srv.store.ListAudit(runID, 20)
	if err != nil {
		t.Fatal(err)
	}
	foundAllow := false
	for _, entry := range audit {
		if entry.Tool == "export_full" && entry.Action == "allow" {
			foundAllow = true
		}
	}
	if !foundAllow {
		t.Fatalf("allowed full export was not audited: %+v", audit)
	}
}

// A running run is refused with 409 for full export (no mixed snapshot); the
// default timeline export remains available.
func TestFullExportRejectsRunningRun(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	runID := createArchivedRun(t, ts)
	writeArchivedPlanner(t, srv, runID)
	srv.runs.begin(runID)
	defer srv.runs.end(runID)
	status, body := request(t, ts, http.MethodGet, "/api/runs/"+runID+"/export?scope=full", nil)
	if status != http.StatusConflict {
		t.Fatalf("running full export = %d, want 409: %s", status, body)
	}
	if !strings.Contains(string(body), "正在执行") {
		t.Fatalf("running export error is not explicit: %s", body)
	}
	status, body = request(t, ts, http.MethodGet, "/api/runs/"+runID+"/export", nil)
	if status != http.StatusOK {
		t.Fatalf("running timeline export = %d, want 200: %s", status, body)
	}
}

// The full bundle carries the remaining DB primary data and the verified
// archive flag.
func TestFullExportIncludesSubtimelineGenesisTrustDeliveries(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	runID := createArchivedRun(t, ts)
	writeArchivedPlanner(t, srv, runID)
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tstore.AppendSubEvent(t.Context(), timeline.SubEvent{
		RunID: runID, AssignmentID: "asg-export", Tool: "shell",
		ResultSummary: "SUBTIMELINE-MARKER", Private: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tstore.RecordDelivery(t.Context(), runID, "asg-export", "msg-1"); err != nil {
		t.Fatal(err)
	}
	if err := tstore.BumpTrust(t.Context(), runID, "worker-a", "general", 0.1); err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, http.MethodGet, "/api/runs/"+runID+"/export?scope=full", nil)
	if status != http.StatusOK {
		t.Fatalf("full export = %d %s", status, body)
	}
	exported := string(body)
	for _, want := range []string{
		`"subtimeline"`, `"genesis"`, `"timelineMeta"`, `"teamTrust"`, `"teamDeliveries"`,
		`"archiveVerified":true`, `"snapshot"`, "SUBTIMELINE-MARKER", "asg-export",
		"ARCHIVE-EXPORT-MARKER", `"dir":"archives/` + runID + `"`,
	} {
		if !strings.Contains(exported, want) {
			t.Fatalf("full export missing %s: %s", want, exported)
		}
	}
	if !strings.Contains(exported, `"verified":true`) {
		t.Fatalf("session file was not marked verified: %s", exported)
	}
}

// Deleting a run removes both its workspace and its server-owned archive.
func TestDeleteRunRemovesArchive(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	runID := createArchivedRun(t, ts)
	writeArchivedPlanner(t, srv, runID)
	workspace := filepath.Join(srv.Config().Workspace, runID)
	if _, err := os.Stat(workspace); err != nil {
		t.Fatalf("run workspace missing: %v", err)
	}
	archiveDir := timeline.SessionArchiveDir(srv.Config().DataDir, runID)
	if _, err := os.Stat(archiveDir); err != nil {
		t.Fatalf("run archive missing: %v", err)
	}
	status, body := request(t, ts, http.MethodDelete, "/api/runs/"+runID, nil)
	if status != http.StatusOK {
		t.Fatalf("delete run = %d %s", status, body)
	}
	if _, err := os.Stat(archiveDir); !os.IsNotExist(err) {
		t.Fatalf("deleted run's archive still exists: %v", err)
	}
	if _, err := os.Stat(workspace); !os.IsNotExist(err) {
		t.Fatalf("deleted run's workspace still exists: %v", err)
	}
}

// Deleting a project cleans every run's workspace and archive.
func TestDeleteProjectRemovesRunDirectories(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	project, err := srv.store.CreateProject(store.Project{Name: "Forensic Project"})
	if err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, http.MethodPost, "/api/projects/"+project.ID+"/conversations", map[string]any{
		"target": "chal.test", "objective": "project run", "goalMode": true, "sessionArchive": true,
	})
	if status != http.StatusCreated {
		t.Fatalf("create project run = %d %s", status, body)
	}
	var created createdRun
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	runID := created.Run.ID
	writeArchivedPlanner(t, srv, runID)
	workspace := filepath.Join(srv.Config().Workspace, runID)
	archiveDir := timeline.SessionArchiveDir(srv.Config().DataDir, runID)
	status, body = request(t, ts, http.MethodDelete, "/api/projects/"+project.ID, nil)
	if status != http.StatusOK {
		t.Fatalf("delete project = %d %s", status, body)
	}
	for _, dir := range []string{workspace, archiveDir} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("project deletion left %s: %v", dir, err)
		}
	}
}
