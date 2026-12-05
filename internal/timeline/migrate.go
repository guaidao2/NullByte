package timeline

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/guaidao2/nullbyte/internal/store"
)

// MigrateRunLayouts upgrades databases written by 0a781a4 (which created
// per-run workspace directories but had no workspace_isolated column).
//
// A run whose <workspace>/<runID> directory already exists is marked isolated,
// so an upgrade never silently falls back to the shared root. If that run also
// has the old in-workspace `.nullbyte/sessions` directory, it is marked
// legacy_archive: the files are shown read-only in a full export and are never
// imported, re-encoded, verified or deleted. This is intentionally not a
// trusted migration; the source stays exactly where it was.
//
// Runs created by e1 or later are already isolated=1 and are never scanned.
// It is idempotent and is called once at server/CLI startup.
func MigrateRunLayouts(st *store.Store, workspace string) (int, error) {
	if st == nil {
		return 0, fmt.Errorf("timeline: nil store for layout migration")
	}
	layouts, err := st.RunLayouts()
	if err != nil {
		return 0, err
	}
	isolated := 0
	for _, layout := range layouts {
		if layout.WorkspaceIsolated {
			continue
		}
		dir := filepath.Join(workspace, layout.ID)
		info, statErr := os.Lstat(dir)
		if statErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if err := st.SetRunWorkspaceIsolated(layout.ID, true); err != nil {
			return isolated, err
		}
		isolated++
		legacyDir := filepath.Join(dir, ".nullbyte", "sessions")
		if legacyInfo, legacyErr := os.Lstat(legacyDir); legacyErr == nil &&
			legacyInfo.IsDir() && legacyInfo.Mode()&os.ModeSymlink == 0 {
			if err := st.SetRunLegacyArchive(layout.ID, true); err != nil {
				log.Printf("timeline: mark legacy archive for run %s: %v", layout.ID, err)
			}
		}
	}
	return isolated, nil
}
