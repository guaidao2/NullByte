package timeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
)

const archiveMarker = "nullbyte-archive-marker"

func readArchive(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("archive line is not valid JSON: %v\n%s", err, line)
		}
	}
	return string(raw)
}

// With the switch on, the worker archive keeps the complete model/tool exchange:
// full request messages, reasoning, full tool arguments, and the raw shell
// output. The marker is also in the worker's secret list, proving the archive
// is not passed through the subtimeline redactor.
func TestAgentWorkerArchiveWritesFullUnredactedExchanges(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	assignment, err := tl.Assign(context.Background(), runID, AssignmentDraft{
		Target: "http://chal", Objective: "probe the archive",
	})
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	dataDir := t.TempDir()
	archivePath := filepath.Join(SessionArchiveDir(dataDir, runID), SessionArchiveFileName(assignment.ID))
	archive, err := NewSessionArchive(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	taskResult, _ := json.Marshal(WorkerResult{
		Evidence: []EvidenceDraft{{Target: "http://chal", Summary: "seen", Body: "raw"}},
		Findings: []WorkerFinding{{Kind: FindingResult, Title: "probed", Target: "http://chal"}},
		Done:     true,
	})
	provider := &fakeProvider{responses: []llm.Response{
		{
			Reasoning: "worker-reasoning-marker",
			ToolCalls: []llm.ToolCall{{
				ID: "w1", Name: "shell",
				Arguments: json.RawMessage(`{"command":"echo ` + archiveMarker + `"}`),
			}},
		},
		{ToolCalls: []llm.ToolCall{{ID: "w2", Name: "task_result", Arguments: taskResult}}},
		{Content: "done"},
	}}
	worker := &AgentWorker{
		Store: tl.st, TimelineStore: tl, Config: config.Config{Workspace: workspace},
		Provider: provider, Model: "test", Archive: archive,
		Secrets: []string{archiveMarker},
	}
	if _, err := worker.Run(context.Background(), WorkerInput{Goal: goal, Assignment: assignment}); err != nil {
		t.Fatal(err)
	}
	raw := readArchive(t, archivePath)
	for _, want := range []string{
		`"kind":"llm_exchange"`, `"reasoning":"worker-reasoning-marker"`,
		`"tool":"shell"`, `"arguments":{"command":"echo ` + archiveMarker + `"}`,
		`"stdout":"` + archiveMarker, `"kind":"tool_result"`, `"run_finished"`,
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("archive missing %s:\n%s", want, raw)
		}
	}
	// The archive is write-only: nothing from the archive file is injected into
	// a later model request.
	for _, req := range provider.requests {
		if strings.Contains(req.System, ".nullbyte") {
			t.Fatalf("archive path leaked into a system prompt: %s", req.System)
		}
		for _, message := range req.Messages {
			if strings.Contains(message.Content, ".nullbyte") {
				t.Fatalf("archive path leaked into a model request: %s", message.Content)
			}
		}
	}
}

// A run that did not opt in creates no archive directory and no file.
func TestAgentWorkerWithoutArchiveWritesNoFiles(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	assignment, err := tl.Assign(context.Background(), runID, AssignmentDraft{
		Target: "http://chal", Objective: "probe without archive",
	})
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	taskResult, _ := json.Marshal(WorkerResult{
		Evidence: []EvidenceDraft{{Target: "http://chal", Summary: "seen", Body: "raw"}},
		Done:     true,
	})
	provider := &fakeProvider{responses: []llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "w1", Name: "task_result", Arguments: taskResult}}},
		{Content: "done"},
	}}
	worker := &AgentWorker{
		Store: tl.st, TimelineStore: tl, Config: config.Config{Workspace: workspace},
		Provider: provider, Model: "test",
	}
	if _, err := worker.Run(context.Background(), WorkerInput{Goal: goal, Assignment: assignment}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".nullbyte")); !os.IsNotExist(err) {
		t.Fatalf("archive directory exists for an unarchived run: %v", err)
	}
}

// The planner archive holds the complete request (system/messages/tools) and
// the response for a single-shot plan.
func TestPlannerArchiveWritesRequestAndResponse(t *testing.T) {
	_, runID, goal := seedToolRun(t)
	archive, err := NewSessionArchive(filepath.Join(t.TempDir(), SessionArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	provider := &fakeProvider{responses: []llm.Response{
		{Content: `{"assignments":[],"findings":[],"goalAchieved":false,"note":"planner-note-marker"}`},
	}}
	planner := &LLMPlanner{Provider: provider, Model: "test", Archive: archive}
	if _, err := planner.Plan(context.Background(), PlanInput{RunID: runID, Goal: goal}); err != nil {
		t.Fatal(err)
	}
	raw := readArchive(t, archive.Path())
	for _, want := range []string{
		`"kind":"llm_exchange"`, "planner-note-marker",
		"orchestrator of an evidence-native", `"plan_finished"`,
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("planner archive missing %s:\n%s", want, raw)
		}
	}
}

// The archive file name mapping cannot escape the archive directory.
func TestSessionArchiveFileNameIsSafe(t *testing.T) {
	cases := map[string]string{
		"assignment-abc": "assignment-abc.jsonl",
		"../escape":      "_escape.jsonl",
		"planner":        "assignment.jsonl",
		"":               "assignment.jsonl",
		`a\b`:            "a_b.jsonl",
	}
	for input, want := range cases {
		if got := SessionArchiveFileName(input); got != want {
			t.Fatalf("SessionArchiveFileName(%q) = %q, want %q", input, got, want)
		}
	}
}
