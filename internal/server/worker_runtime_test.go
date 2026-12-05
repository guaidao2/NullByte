package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

func TestWorkerToolSurface(t *testing.T) {
	reg := WorkerTools(config.Default(), nil)
	names := reg.Names()
	want := map[string]bool{
		"shell": true, "read_file": true, "read_image": true, "write_file": true,
		"edit_file": true, "list_dir": true, "grep": true, "http_request": true,
	}
	if len(names) != len(want) {
		t.Fatalf("tools = %v, want exactly the 8 core tools", names)
	}
	for _, name := range names {
		if !want[name] {
			t.Fatalf("unexpected tool %q in %v", name, names)
		}
	}
	for _, banned := range []string{"hint_add", "board_read", "board_write", "skill_list", "knowledge_find", "report_export"} {
		for _, name := range names {
			if name == banned {
				t.Fatalf("legacy tool %q is still exposed", banned)
			}
		}
	}
}

// The authoritative archive lives outside the worker workspace, so the file
// tools cannot read it even when handed the absolute path.
func TestWorkerFileToolsCannotReachArchive(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	workspace := filepath.Join(root, "workspace", "run-a")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	archiveDir := timeline.SessionArchiveDir(dataDir, "run-a")
	archive, err := timeline.NewSessionArchive(filepath.Join(archiveDir, timeline.SessionArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	archive.Status("planner", "started", nil)
	cfg := config.Default()
	cfg.Workspace = workspace
	cfg.DataDir = dataDir
	reg := WorkerTools(cfg, nil)
	for _, call := range []llm.ToolCall{
		{Name: "read_file", Arguments: json.RawMessage(`{"path":` + quoteJSON(filepath.Join(archiveDir, timeline.SessionArchiveFile)) + `}`)},
		{Name: "list_dir", Arguments: json.RawMessage(`{"path":` + quoteJSON(archiveDir) + `}`)},
	} {
		out, err := reg.Execute(context.Background(), call)
		if err == nil {
			t.Fatalf("%s reached the server archive: %q", call.Name, out)
		}
	}
}

func quoteJSON(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}
