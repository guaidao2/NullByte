package timeline

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// LegacyArchive is the read-only view of a 0a781a4 in-workspace archive. It is
// never hash-verified and never merged into the authoritative `sessions` list:
// callers must treat Legacy/Verified as its provenance marker.
type LegacyArchive struct {
	Present     bool          `json:"present"`
	Legacy      bool          `json:"legacy"`
	Dir         string        `json:"dir,omitempty"`
	Verified    bool          `json:"verified"`
	Files       []SessionFile `json:"files"`
	Truncated   bool          `json:"truncated,omitempty"`
	LimitReason string        `json:"limitReason,omitempty"`
	Error       string        `json:"error,omitempty"`
}

// ReadLegacySessionArchive lists the old `.nullbyte/sessions` directory of a
// migrated run without touching it. Files are read as-is; symlinks, FIFOs,
// devices and oversized files are refused. The source directory is never
// removed or rewritten.
func ReadLegacySessionArchive(workspace, runID string) LegacyArchive {
	result := LegacyArchive{Legacy: true, Verified: false, Files: []SessionFile{}}
	if ValidateRunID(runID) != nil {
		result.Error = "unsafe run id"
		return result
	}
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		result.Error = "workspace root is empty"
		return result
	}
	dir := filepath.Join(workspace, runID, ".nullbyte", "sessions")
	result.Dir = filepath.ToSlash(filepath.Join("workspace", runID, ".nullbyte", "sessions"))
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return result
	}
	if err != nil {
		result.Error = err.Error()
		return result
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		result.Error = "legacy archive path is not a real directory"
		return result
	}
	result.Present = true
	entries, err := os.ReadDir(dir)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".jsonl") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	if len(names) > maxArchiveFiles {
		result.Truncated = true
		result.LimitReason = fmt.Sprintf("more than %d legacy files; only the first %d are shown", maxArchiveFiles, maxArchiveFiles)
		names = names[:maxArchiveFiles]
	}
	var total int64
	for _, name := range names {
		path := filepath.Join(dir, name)
		file := SessionFile{Name: name}
		fileInfo, infoErr := os.Lstat(path)
		if infoErr != nil {
			file.Error = infoErr.Error()
			result.Files = append(result.Files, file)
			continue
		}
		file.Size = fileInfo.Size()
		file.ModTime = fileInfo.ModTime().UTC().Format(time.RFC3339Nano)
		if fileInfo.Mode()&os.ModeSymlink != 0 || !fileInfo.Mode().IsRegular() || fileLinkCount(fileInfo) > 1 {
			file.Error = "not a regular file"
			result.Files = append(result.Files, file)
			continue
		}
		if fileInfo.Size() > maxArchiveFileBytes {
			file.Error = fmt.Sprintf("file too large (%d bytes); not inlined", fileInfo.Size())
			result.Files = append(result.Files, file)
			continue
		}
		if total+fileInfo.Size() > maxArchiveTotalBytes {
			result.Truncated = true
			if result.LimitReason == "" {
				result.LimitReason = fmt.Sprintf("legacy archive exceeds %d bytes", maxArchiveTotalBytes)
			}
			file.Error = "skipped: total size cap"
			result.Files = append(result.Files, file)
			continue
		}
		total += fileInfo.Size()
		content, readErr := os.ReadFile(path)
		if readErr != nil {
			file.Error = readErr.Error()
			result.Files = append(result.Files, file)
			continue
		}
		// Deliberately no hash/manifest verification: legacy files are shown
		// as raw evidence with verified=false.
		file.Content = string(content)
		file.Verified = false
		result.Files = append(result.Files, file)
	}
	return result
}
