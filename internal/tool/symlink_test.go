package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/llm"
)

// A symlink created inside the workspace must not let a file tool reach the
// host, another run, or the server archive directory.
func TestFileToolsRejectSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("OUTSIDE-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
	reg := Build(Env{Workspace: root})
	call := func(name, args string) error {
		_, err := reg.Execute(context.Background(), llm.ToolCall{Name: name, Arguments: json.RawMessage(args)})
		return err
	}
	for _, tc := range []struct {
		name string
		args string
	}{
		{"read_file", `{"path":"escape/secret.txt"}`},
		{"write_file", `{"path":"escape/new.txt","content":"x"}`},
		{"list_dir", `{"path":"escape"}`},
		{"grep", `{"pattern":"OUTSIDE","path":"escape"}`},
	} {
		if err := call(tc.name, tc.args); err == nil {
			t.Fatalf("%s followed a symlink outside the workspace", tc.name)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("write_file wrote outside the workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "escape", "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("write_file wrote through the symlink: %v", err)
	}
}

// A dangling symlink (target file does not exist yet) must not be treated as a
// normal missing directory and used to create the target outside the workspace.
func TestFileToolsRejectDanglingSymlinkWrite(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "does-not-exist.txt") // parent exists, file does not
	link := filepath.Join(root, "dangling")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
	reg := Build(Env{Workspace: root})
	if _, err := reg.Execute(context.Background(), llm.ToolCall{
		Name: "write_file", Arguments: json.RawMessage(`{"path":"dangling/new.txt","content":"x"}`),
	}); err == nil {
		t.Fatal("write_file accepted a dangling symlink path")
	}
	if _, err := reg.Execute(context.Background(), llm.ToolCall{
		Name: "edit_file", Arguments: json.RawMessage(`{"path":"dangling/new.txt","old_string":"a","new_string":"b"}`),
	}); err == nil {
		t.Fatal("edit_file accepted a dangling symlink path")
	}
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == "new.txt" {
			t.Fatalf("write_file created a file outside the workspace: %v", entry.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "does-not-exist.txt")); !os.IsNotExist(err) {
		t.Fatalf("dangling target was created: %v", err)
	}
}

// A symlink to a path inside the workspace is still usable.
func TestFileToolsAllowInternalSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "real")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "ok.txt"), []byte("OK-MARKER"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "internal")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
	reg := Build(Env{Workspace: root})
	out, err := reg.Execute(context.Background(), llm.ToolCall{
		Name: "read_file", Arguments: json.RawMessage(`{"path":"internal/ok.txt"}`),
	})
	if err != nil || !strings.Contains(out, "OK-MARKER") {
		t.Fatalf("internal symlink read = %q, %v", out, err)
	}
	// Writing through an internal symlink is allowed and lands inside the
	// resolved target.
	if _, err := reg.Execute(context.Background(), llm.ToolCall{
		Name: "write_file", Arguments: json.RawMessage(`{"path":"internal/new.txt","content":"NEW-MARKER"}`),
	}); err != nil {
		t.Fatalf("internal symlink write failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(target, "new.txt"))
	if err != nil || string(data) != "NEW-MARKER" {
		t.Fatalf("internal symlink write = %q, %v", data, err)
	}
	out, err = reg.Execute(context.Background(), llm.ToolCall{
		Name: "read_file", Arguments: json.RawMessage(`{"path":"internal/new.txt"}`),
	})
	if err != nil || !strings.Contains(out, "NEW-MARKER") {
		t.Fatalf("internal symlink read-back = %q, %v", out, err)
	}
}
