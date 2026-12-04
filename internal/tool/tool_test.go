package tool

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/llm"
)

func newEnv(t *testing.T) Env {
	t.Helper()
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	return Env{Workspace: workspace}
}

func call(reg *Registry, name string, args any) (string, error) {
	data, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	return reg.Execute(context.Background(), llm.ToolCall{Name: name, Arguments: data})
}

func TestFileTools(t *testing.T) {
	env := newEnv(t)
	reg := Build(env).Filter([]string{"write_file", "read_file", "edit_file", "list_dir", "grep"})

	if _, err := call(reg, "write_file", map[string]any{"path": "notes/a.txt", "content": "alpha\nbeta\n"}); err != nil {
		t.Fatal(err)
	}
	body, err := call(reg, "read_file", map[string]any{"path": "notes/a.txt"})
	if err != nil || !strings.Contains(body, "alpha") {
		t.Fatalf("read: %q %v", body, err)
	}
	if _, err := call(reg, "edit_file", map[string]any{"path": "notes/a.txt", "old_string": "beta", "new_string": "gamma"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(reg, "edit_file", map[string]any{"path": "notes/a.txt", "old_string": "zzz", "new_string": "x"}); err == nil {
		t.Fatal("editing a missing string should fail")
	}
	list, err := call(reg, "list_dir", map[string]any{"path": "notes"})
	if err != nil || !strings.Contains(list, "a.txt") {
		t.Fatalf("list: %q %v", list, err)
	}
	matches, err := call(reg, "grep", map[string]any{"pattern": "gamma", "path": "notes"})
	if err != nil || !strings.Contains(matches, "a.txt") {
		t.Fatalf("grep: %q %v", matches, err)
	}
}

func TestShellTool(t *testing.T) {
	env := newEnv(t)
	reg := Build(env).Filter([]string{"shell"})
	out, err := call(reg, "shell", map[string]any{"command": "echo nullbyte"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "exit=0") || !strings.Contains(out, "nullbyte") {
		t.Fatalf("shell output: %s", out)
	}
}

func TestFilterMcpWildcard(t *testing.T) {
	reg := NewRegistry([]Spec{
		{Name: "shell", Fn: func(context.Context, []byte) (string, error) { return "", nil }},
		{Name: "mcp__a__b", Fn: func(context.Context, []byte) (string, error) { return "", nil }},
	})
	filtered := reg.Filter([]string{"mcp__*"})
	if len(filtered.Names()) != 1 || filtered.Names()[0] != "mcp__a__b" {
		t.Fatalf("names = %v", filtered.Names())
	}
}

func TestReadImageToolRejectsUnsupportedFile(t *testing.T) {
	env := newEnv(t)
	if err := os.WriteFile(filepath.Join(env.Workspace, "not-image.txt"), []byte("plain text"), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := Build(env).Filter([]string{"read_image"})
	if _, _, err := reg.ExecuteWithImages(context.Background(), llm.ToolCall{
		Name: "read_image", Arguments: json.RawMessage(`{"path":"not-image.txt"}`),
	}); err == nil {
		t.Fatal("read_image accepted a non-image file")
	}
}

func TestReadImageTool(t *testing.T) {
	env := newEnv(t)
	const png1x1 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	data, err := base64.StdEncoding.DecodeString(png1x1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.Workspace, "pixel.png"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	reg := Build(env).Filter([]string{"read_image"})
	text, images, err := reg.ExecuteWithImages(context.Background(), llm.ToolCall{
		Name: "read_image", Arguments: json.RawMessage(`{"path":"pixel.png"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(images) != 1 || images[0].MIME != "image/png" || images[0].Data == "" {
		t.Fatalf("images = %+v, text = %q", images, text)
	}
}
