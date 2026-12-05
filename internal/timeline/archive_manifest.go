package timeline

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ArchiveManifestFile is the expected state of one authoritative JSONL file.
// It is intentionally stricter than the hash chain alone: the last hash and
// line count are anchored here, so a tail truncation, whole-file deletion or an
// unexpected extra file is detectable at export time.
type ArchiveManifestFile struct {
	Kind     string `json:"kind"`
	Lines    int64  `json:"lines"`
	LastHash string `json:"lastHash"`
	Size     int64  `json:"size"`
}

// ArchiveManifest is the per-run index kept next to the archive files. It is
// written only by the server process, never by a worker.
type ArchiveManifest struct {
	RunID      string                         `json:"runId"`
	Files      map[string]ArchiveManifestFile `json:"files"`
	Incomplete bool                           `json:"incomplete,omitempty"`
	Error      string                         `json:"error,omitempty"`
	UpdatedAt  string                         `json:"updatedAt"`
}

const archiveManifestName = "manifest.json"

// ArchiveManifestSink persists the manifest in the database as a second copy.
// The archive directory is worker-adjacent on the same OS user; the DB copy
// preserves the original expected shape (file list, record count, last hash,
// size) even if files are deleted or truncated.
type ArchiveManifestSink func(ArchiveManifest) error

var (
	archiveSinkMu sync.RWMutex
	archiveSink   ArchiveManifestSink
)

// SetArchiveManifestSink installs the DB-backed copy. It is set once at
// server/CLI startup; the last one wins, which is correct for one instance.
func SetArchiveManifestSink(sink ArchiveManifestSink) {
	archiveSinkMu.Lock()
	defer archiveSinkMu.Unlock()
	archiveSink = sink
}

func persistArchiveManifest(manifest ArchiveManifest) {
	archiveSinkMu.RLock()
	sink := archiveSink
	archiveSinkMu.RUnlock()
	if sink == nil {
		return
	}
	if err := sink(manifest); err != nil {
		log.Printf("timeline: persist archive manifest in DB: %v", err)
	}
}

func archiveManifestPath(dir string) string {
	return filepath.Join(dir, archiveManifestName)
}

func readArchiveManifest(dir string) (ArchiveManifest, bool, error) {
	path := archiveManifestPath(dir)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return ArchiveManifest{}, false, nil
	}
	if err != nil {
		return ArchiveManifest{}, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return ArchiveManifest{}, false, fmt.Errorf("archive manifest is not a regular file")
	}
	if info.Size() > 8<<20 {
		return ArchiveManifest{}, false, fmt.Errorf("archive manifest is too large")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ArchiveManifest{}, false, err
	}
	var manifest ArchiveManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return ArchiveManifest{}, false, fmt.Errorf("decode archive manifest: %w", err)
	}
	if manifest.Files == nil {
		manifest.Files = map[string]ArchiveManifestFile{}
	}
	return manifest, true, nil
}

func writeArchiveManifest(dir string, manifest ArchiveManifest) error {
	if err := ensureArchiveDir(dir); err != nil {
		return err
	}
	manifest.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if manifest.Files == nil {
		manifest.Files = map[string]ArchiveManifestFile{}
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, "manifest-*.tmp")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(archiveFileMode); err != nil {
		_ = temp.Close()
		return err
	}
	if _, err := temp.Write(append(raw, '\n')); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempName, archiveManifestPath(dir)); err != nil {
		return err
	}
	persistArchiveManifest(manifest)
	return nil
}

// withArchiveManifest serializes one read-modify-write of the manifest.
func withArchiveManifest(dir string, fn func(*ArchiveManifest)) error {
	path := archiveManifestPath(dir)
	mu := archivePathMutex(path)
	mu.Lock()
	defer mu.Unlock()
	release, err := lockArchiveFile(path)
	if err != nil {
		return err
	}
	defer release()
	manifest, _, err := readArchiveManifest(dir)
	if err != nil {
		return err
	}
	if manifest.Files == nil {
		manifest.Files = map[string]ArchiveManifestFile{}
	}
	if manifest.RunID == "" {
		manifest.RunID = filepath.Base(strings.TrimSpace(dir))
	}
	fn(&manifest)
	return writeArchiveManifest(dir, manifest)
}

func archiveKindForName(name string) string {
	if name == SessionArchiveFile {
		return "planner"
	}
	return "worker"
}

// registerArchiveFile adds one expected file to the manifest and reconciles an
// entry that is already present. The anchor is monotonic: a file may grow past
// the recorded state and be rescanned upward, but a file that is shorter than
// the anchor is never allowed to shrink the manifest. Instead the manifest is
// marked incomplete and the original expected lines/size/last hash are kept.
func registerArchiveFile(path string) error {
	dir := filepath.Dir(path)
	name := filepath.Base(path)
	if err := ensureArchiveDir(dir); err != nil {
		return err
	}
	return withArchiveManifest(dir, func(manifest *ArchiveManifest) {
		entry := manifest.Files[name]
		entry.Kind = archiveKindForName(name)
		info, statErr := os.Lstat(path)
		if statErr == nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			last, lines, verifyErr := verifyArchiveFile(path)
			if verifyErr != nil {
				addManifestError(manifest, fmt.Sprintf("%s: %v", name, verifyErr))
				manifest.Files[name] = entry
				return
			}
			actual := ArchiveManifestFile{
				Kind: archiveKindForName(name), Lines: lines, LastHash: last, Size: info.Size(),
			}
			manifest.Files[name] = applyAnchoredFileState(manifest, name, actual)
			return
		}
		manifest.Files[name] = entry
	})
}

// applyAnchoredFileState only moves an existing anchor upward. A shrink or a
// same-size hash change is recorded as an integrity error and the old anchor is
// kept, so a full export can never turn this into `ok/verified`.
func applyAnchoredFileState(manifest *ArchiveManifest, name string, actual ArchiveManifestFile) ArchiveManifestFile {
	entry := manifest.Files[name]
	anchored := entry.Lines > 0 || entry.LastHash != ""
	actual.Kind = archiveKindForName(name)
	if anchored {
		if actual.Lines < entry.Lines || actual.Size < entry.Size {
			addManifestError(manifest, fmt.Sprintf("%s: file is shorter than the manifest anchor (%d/%d lines, %d/%d bytes)",
				name, actual.Lines, entry.Lines, actual.Size, entry.Size))
			return entry
		}
		if actual.Lines == entry.Lines && actual.Size == entry.Size &&
			entry.LastHash != "" && actual.LastHash != entry.LastHash {
			addManifestError(manifest, name+": file hash differs from the manifest anchor")
			return entry
		}
	}
	return actual
}

func addManifestError(manifest *ArchiveManifest, message string) {
	manifest.Incomplete = true
	if manifest.Error == "" {
		manifest.Error = message
	} else if !strings.Contains(manifest.Error, message) {
		manifest.Error += "; " + message
	}
}

// recordArchiveAppend updates the manifest after an authoritative append. It is
// called while the archive write lock is held. The anchor never shrinks: if the
// on-disk size is below the recorded size the manifest becomes incomplete and
// keeps the larger anchor.
func recordArchiveAppend(path string, delta int64, lastHash string, size int64) error {
	dir := filepath.Dir(path)
	name := filepath.Base(path)
	return withArchiveManifest(dir, func(manifest *ArchiveManifest) {
		entry := manifest.Files[name]
		entry.Kind = archiveKindForName(name)
		entry.Lines += delta
		entry.LastHash = lastHash
		if entry.Size > 0 && size < entry.Size {
			addManifestError(manifest, fmt.Sprintf("%s: on-disk size %d is below manifest anchor %d", name, size, entry.Size))
		} else {
			entry.Size = size
		}
		manifest.Files[name] = entry
	})
}

// setArchiveFileState rewrites one file's absolute state after a tail repair,
// but never below an existing anchor.
func setArchiveFileState(path string, lines int64, lastHash string, size int64) error {
	dir := filepath.Dir(path)
	name := filepath.Base(path)
	return withArchiveManifest(dir, func(manifest *ArchiveManifest) {
		actual := ArchiveManifestFile{Kind: archiveKindForName(name), Lines: lines, LastHash: lastHash, Size: size}
		manifest.Files[name] = applyAnchoredFileState(manifest, name, actual)
	})
}

// markArchiveIncomplete records a permanent integrity warning for the run.
func markArchiveIncomplete(dir, message string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	err := withArchiveManifest(dir, func(manifest *ArchiveManifest) {
		manifest.Incomplete = true
		if manifest.Error == "" {
			manifest.Error = message
		} else if !strings.Contains(manifest.Error, message) {
			manifest.Error += "; " + message
		}
	})
	if err != nil {
		log.Printf("timeline: mark archive incomplete %s: %v", dir, err)
	}
}
