package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

type createdRun struct {
	Run struct {
		ID             string `json:"id"`
		SessionArchive bool   `json:"sessionArchive"`
	} `json:"run"`
}

func TestExportTimelineStaysDefaultAndFullRequiresArchive(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	status, body := request(t, ts, http.MethodPost, "/api/runs", map[string]any{
		"target": "chal.test", "objective": "get the flag", "goalMode": true,
	})
	if status != http.StatusCreated {
		t.Fatalf("create run = %d %s", status, body)
	}
	var created createdRun
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	runID := created.Run.ID
	if runID == "" {
		t.Fatalf("create run returned no id: %s", body)
	}
	// The per-run workspace is created with the run; the run did not opt into
	// the archive, so no archive directory may exist.
	runWorkspace := filepath.Join(srv.Config().Workspace, runID)
	if info, err := os.Stat(runWorkspace); err != nil || !info.IsDir() {
		t.Fatalf("run workspace was not created: %v", err)
	}
	if _, err := os.Stat(timeline.SessionArchiveDir(srv.Config().DataDir, runID)); !os.IsNotExist(err) {
		t.Fatalf("archive directory exists for an unarchived run: %v", err)
	}
	// Default export keeps the historical shape.
	status, body = request(t, ts, http.MethodGet, "/api/runs/"+runID+"/export", nil)
	if status != http.StatusOK {
		t.Fatalf("timeline export = %d %s", status, body)
	}
	for _, key := range []string{`"run"`, `"goal"`, `"events"`, `"findings"`, `"assignments"`} {
		if !strings.Contains(string(body), key) {
			t.Fatalf("timeline export missing %s: %s", key, body)
		}
	}
	for _, key := range []string{`"teamMessages"`, `"privateEvidence"`, `"sessions"`, `"scope":"full"`} {
		if strings.Contains(string(body), key) {
			t.Fatalf("timeline export must not include %s: %s", key, body)
		}
	}
	// Full export is refused while the run has no archive.
	status, body = request(t, ts, http.MethodGet, "/api/runs/"+runID+"/export?scope=full", nil)
	if status != http.StatusConflict {
		t.Fatalf("full export without archive = %d, want 409: %s", status, body)
	}
	if !strings.Contains(string(body), "未启用完整会话归档") {
		t.Fatalf("full export error is not explicit: %s", body)
	}
	// Unknown scope is a bad request, not a silent fallback.
	status, _ = request(t, ts, http.MethodGet, "/api/runs/"+runID+"/export?scope=everything", nil)
	if status != http.StatusBadRequest {
		t.Fatalf("unknown scope = %d, want 400", status)
	}
}

func TestFullExportIncludesArchiveTeamAndPrivateEvidenceButNotWorkspace(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	status, body := request(t, ts, http.MethodPost, "/api/runs", map[string]any{
		"target": "chal.test", "objective": "forensic run", "goalMode": true, "sessionArchive": true,
	})
	if status != http.StatusCreated {
		t.Fatalf("create run = %d %s", status, body)
	}
	var created createdRun
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if !created.Run.SessionArchive {
		t.Fatalf("sessionArchive was not persisted: %s", body)
	}
	runID := created.Run.ID
	runWorkspace := filepath.Join(srv.Config().Workspace, runID)
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	// Raw sessions, including a "secret" that must stay unredacted.
	archive, err := timeline.NewSessionArchive(filepath.Join(timeline.SessionArchiveDir(srv.Config().DataDir, runID), timeline.SessionArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	archive.LLM("planner",
		llm.Request{Model: "test-model", System: "system-prompt-marker", Messages: []llm.Message{{Role: "user", Content: "user-prompt-marker"}}},
		llm.Response{Content: "ARCHIVE-SECRET-MARKER"}, nil, 0)
	if _, err := tstore.PostMessage(t.Context(), timeline.Message{
		RunID: runID, Actor: "worker-a", Kind: timeline.TeamPostCredential,
		Visibility: timeline.VisibilityPrivate, Recipient: "worker-b", Text: "PRIVATE-CHAT-MARKER",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tstore.AppendPrivateEvidence(t.Context(), timeline.PrivateEvidence{
		RunID: runID, Actor: "worker-a", Recipient: "worker-b", Body: "PRIVATE-EVIDENCE-MARKER",
	}); err != nil {
		t.Fatal(err)
	}
	// A workspace file must never appear in the export bundle.
	if err := os.WriteFile(filepath.Join(runWorkspace, "artifact.txt"), []byte("WORKSPACE-ONLY-MARKER"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, body = request(t, ts, http.MethodGet, "/api/runs/"+runID+"/export?scope=full", nil)
	if status != http.StatusOK {
		t.Fatalf("full export = %d %s", status, body)
	}
	exported := string(body)
	for _, want := range []string{
		`"scope":"full"`, `"teamMessages"`, `"privateEvidence"`, `"sessions"`,
		"PRIVATE-CHAT-MARKER", "PRIVATE-EVIDENCE-MARKER", "ARCHIVE-SECRET-MARKER",
		`"name":"planner.jsonl"`, "system-prompt-marker", "user-prompt-marker",
	} {
		if !strings.Contains(exported, want) {
			t.Fatalf("full export missing %s: %s", want, exported)
		}
	}
	if strings.Contains(exported, "WORKSPACE-ONLY-MARKER") {
		t.Fatalf("full export must not include workspace files: %s", exported)
	}
}

func TestDeleteRunRemovesOnlyItsOwnWorkspace(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	create := func() string {
		status, body := request(t, ts, http.MethodPost, "/api/runs", map[string]any{
			"target": "chal.test", "objective": "delete me", "goalMode": true,
		})
		if status != http.StatusCreated {
			t.Fatalf("create run = %d %s", status, body)
		}
		var created createdRun
		if err := json.Unmarshal(body, &created); err != nil {
			t.Fatal(err)
		}
		return created.Run.ID
	}
	runA, runB := create(), create()
	dirA := filepath.Join(srv.Config().Workspace, runA)
	dirB := filepath.Join(srv.Config().Workspace, runB)
	for _, dir := range []string{dirA, dirB} {
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	status, body := request(t, ts, http.MethodDelete, "/api/runs/"+runA, nil)
	if status != http.StatusOK {
		t.Fatalf("delete run = %d %s", status, body)
	}
	if _, err := os.Stat(dirA); !os.IsNotExist(err) {
		t.Fatalf("deleted run's workspace still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirB, "file.txt")); err != nil {
		t.Fatalf("other run's workspace was touched: %v", err)
	}
}
