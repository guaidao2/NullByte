package timeline

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ValidateRunID accepts exactly one safe path element. A run id becomes a
// directory name under the workspace and archive roots, so anything that could
// escape those roots (path separators, ".", "..", control characters or an
// empty id) is refused before it reaches filepath.Join.
func ValidateRunID(runID string) error {
	if runID == "" {
		return fmt.Errorf("timeline: run id is required")
	}
	if strings.TrimSpace(runID) != runID {
		return fmt.Errorf("timeline: unsafe run id %q: surrounding whitespace", runID)
	}
	if runID == "." || runID == ".." {
		return fmt.Errorf("timeline: unsafe run id %q", runID)
	}
	if strings.ContainsAny(runID, `/\`) {
		return fmt.Errorf("timeline: unsafe run id %q: path separator", runID)
	}
	// Windows accepts a drive-relative id such as "C:foo" as more than one path
	// element; reserve these characters everywhere because generated ids never
	// contain them.
	if strings.ContainsAny(runID, `:*?"<>|`) {
		return fmt.Errorf("timeline: unsafe run id %q: reserved path character", runID)
	}
	if filepath.IsAbs(runID) {
		return fmt.Errorf("timeline: unsafe run id %q: absolute path", runID)
	}
	for _, r := range runID {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("timeline: unsafe run id %q: control character", runID)
		}
	}
	return nil
}

// RunWorkspace returns the per-run workspace directory: <root>/<runID>. The
// layout is intentionally one flat directory per run so two runs can never see
// each other's files through the file tools or the worker's cwd. An unsafe id
// returns "" so a caller can never accidentally use filepath.Join(root, "..").
func RunWorkspace(root, runID string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	if err := ValidateRunID(runID); err != nil {
		return ""
	}
	return filepath.Join(root, strings.TrimSpace(runID))
}

// WorkspaceForRun returns the workspace a run must execute in. The isolated
// flag is persisted on the run at creation time: a new run always uses its own
// <root>/<runID> and a missing directory is an error, never a silent fallback
// to the shared root. Only a run explicitly recorded as legacy keeps using the
// shared root it was created with.
func WorkspaceForRun(root, runID string, isolated bool) (string, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return "", fmt.Errorf("timeline: workspace root is required")
	}
	if err := ValidateRunID(runID); err != nil {
		return "", err
	}
	if !isolated {
		return root, nil
	}
	dir := filepath.Join(root, strings.TrimSpace(runID))
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("timeline: run workspace %q is missing (was it deleted?): %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("timeline: run workspace %q is not a real directory", dir)
	}
	return dir, nil
}

// EnsureRunWorkspace creates <root>/<runID> and returns it. It refuses an
// unsafe run id and verifies the resulting path is a direct child of the root,
// so a malicious or imported id can never create a directory outside the
// workspace root.
func EnsureRunWorkspace(root, runID string) (string, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return "", fmt.Errorf("timeline: workspace root is required")
	}
	if err := ValidateRunID(runID); err != nil {
		return "", err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("timeline: resolve workspace root: %w", err)
	}
	dir := filepath.Join(absRoot, strings.TrimSpace(runID))
	rel, err := filepath.Rel(absRoot, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.Dir(dir) != absRoot {
		return "", fmt.Errorf("timeline: run workspace %q escapes %s", dir, absRoot)
	}
	if info, statErr := os.Lstat(dir); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("timeline: run workspace %q is not a real directory", dir)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", fmt.Errorf("timeline: inspect run workspace: %w", statErr)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("timeline: create run workspace: %w", err)
	}
	// MkdirAll does not tighten an existing directory; enforce the per-run mode
	// explicitly so another local user cannot list a run's files.
	_ = os.Chmod(dir, 0o700)
	return dir, nil
}

// RemoveRunWorkspace deletes only <root>/<runID>. The run id must be a single
// path element, so deleting a run can never remove the shared root or escape
// it through a malicious id.
func RemoveRunWorkspace(root, runID string) error {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	if err := ValidateRunID(runID); err != nil {
		return err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	target := filepath.Join(absRoot, strings.TrimSpace(runID))
	if filepath.Dir(target) != absRoot {
		return fmt.Errorf("timeline: refusing to remove workspace outside %s", absRoot)
	}
	if err := os.RemoveAll(target); err != nil {
		return fmt.Errorf("timeline: remove run workspace: %w", err)
	}
	return nil
}
