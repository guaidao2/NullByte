package timeline

import (
	"os"
	"path/filepath"
	"testing"
)

// Two runs must never see each other's files: each one gets its own directory
// under the workspace root.
func TestRunWorkspaceIsolation(t *testing.T) {
	root := t.TempDir()
	runA, err := EnsureRunWorkspace(root, "run-a")
	if err != nil {
		t.Fatal(err)
	}
	runB, err := EnsureRunWorkspace(root, "run-b")
	if err != nil {
		t.Fatal(err)
	}
	if runA == runB {
		t.Fatalf("runs share a workspace: %q", runA)
	}
	if err := os.WriteFile(filepath.Join(runA, "only-a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runB, "only-b.txt"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(runA, "only-b.txt")); !os.IsNotExist(err) {
		t.Fatalf("run A can see run B's file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runB, "only-a.txt")); !os.IsNotExist(err) {
		t.Fatalf("run B can see run A's file: %v", err)
	}
	if got, err := WorkspaceForRun(root, "run-a", true); err != nil || got != runA {
		t.Fatalf("WorkspaceForRun(run-a) = %q, %v, want %q", got, err, runA)
	}
}

// A run created before per-run isolation has an explicit legacy marker and may
// use the shared root. A new run whose directory disappeared must fail instead
// of silently falling back to the shared root.
func TestWorkspaceForRunLegacyMarkerAndMissingDirectory(t *testing.T) {
	root := t.TempDir()
	if got, err := WorkspaceForRun(root, "legacy-run", false); err != nil || got != root {
		t.Fatalf("legacy fallback = %q, %v, want root %q", got, err, root)
	}
	if _, err := WorkspaceForRun(root, "new-run", true); err == nil {
		t.Fatal("a missing isolated workspace must be an error, not a shared-root fallback")
	}
	runA, err := EnsureRunWorkspace(root, "run-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(runA); err != nil {
		t.Fatal(err)
	}
	if _, err := WorkspaceForRun(root, "run-a", true); err == nil {
		t.Fatal("deleting an isolated workspace must not enable the legacy fallback")
	}
}

// An unsafe run id must never create or resolve a directory outside the root.
func TestRunWorkspaceRejectsPathTraversal(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Dir(root)
	for _, id := range []string{"..", ".", "../escape", `..\escape`, "a/b", `a\b`, "", "  ", "bad\x00id", "bad\nid"} {
		if _, err := EnsureRunWorkspace(root, id); err == nil {
			t.Fatalf("EnsureRunWorkspace(%q) unexpectedly succeeded", id)
		}
		if _, err := WorkspaceForRun(root, id, true); err == nil {
			t.Fatalf("WorkspaceForRun(%q) unexpectedly succeeded", id)
		}
	}
	if _, err := os.Stat(filepath.Join(parent, "escape")); !os.IsNotExist(err) {
		t.Fatalf("path traversal created a directory outside the root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "..", "escape")); !os.IsNotExist(err) {
		t.Fatalf("path traversal created a sibling directory: %v", err)
	}
}

// A symlink where the run directory should be is never followed.
func TestRunWorkspaceRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "run-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
	if _, err := WorkspaceForRun(root, "run-link", true); err == nil {
		t.Fatal("WorkspaceForRun followed a symlink")
	}
	if _, err := EnsureRunWorkspace(root, "run-link"); err == nil {
		t.Fatal("EnsureRunWorkspace accepted a symlink as the run workspace")
	}
}

func TestRemoveRunWorkspaceOnlyRemovesItsOwnDirectory(t *testing.T) {
	root := t.TempDir()
	runA, _ := EnsureRunWorkspace(root, "run-a")
	dirB, _ := EnsureRunWorkspace(root, "run-b")
	if err := RemoveRunWorkspace(root, "run-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(runA); !os.IsNotExist(err) {
		t.Fatalf("run-a workspace still exists: %v", err)
	}
	if _, err := os.Stat(dirB); err != nil {
		t.Fatalf("run-b workspace was removed with run-a: %v", err)
	}
	// An unsafe id must never delete the root or escape it.
	for _, id := range []string{".", "..", "../escape", `..\escape`, "a/b", "bad\x00id"} {
		if err := RemoveRunWorkspace(root, id); err == nil {
			t.Fatalf("RemoveRunWorkspace(%q) unexpectedly succeeded", id)
		}
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("workspace root was removed: %v", err)
	}
}

// EnsureRunWorkspace refuses a missing run id instead of silently returning the
// shared root (which would erase isolation for a mis-called path).
func TestEnsureRunWorkspaceRequiresRunID(t *testing.T) {
	if _, err := EnsureRunWorkspace(t.TempDir(), "  "); err == nil {
		t.Fatal("expected an error for an empty run id")
	}
}
