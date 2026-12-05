package store

import (
	"fmt"
	"path/filepath"
	"strings"
)

// validateRunID accepts exactly one safe path element. Run ids become directory
// names under the workspace and archive roots, so the persistence boundary must
// reject anything that could escape those roots (path separators, ".", "..",
// control characters or an empty id).
func validateRunID(id string) error {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return fmt.Errorf("run id is required")
	}
	if trimmed != id {
		return fmt.Errorf("run id %q has surrounding whitespace", id)
	}
	if trimmed == "." || trimmed == ".." {
		return fmt.Errorf("unsafe run id %q", id)
	}
	if strings.ContainsAny(trimmed, `/\`) {
		return fmt.Errorf("unsafe run id %q: path separator", id)
	}
	if strings.ContainsAny(trimmed, `:*?"<>|`) {
		return fmt.Errorf("unsafe run id %q: reserved path character", id)
	}
	if filepath.IsAbs(trimmed) {
		return fmt.Errorf("unsafe run id %q: absolute path", id)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("unsafe run id %q: control character", id)
		}
	}
	return nil
}
