//go:build !windows

package timeline

import (
	"os"
	"syscall"
)

// openArchiveAppend opens the authoritative archive for append and refuses to
// follow a symlink (O_NOFOLLOW). The mode only applies on creation; callers
// chmod an existing file back to 0600.
func openArchiveAppend(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, archiveFileMode)
}

// openArchiveExclusive creates a new file and refuses symlinks/races.
func openArchiveExclusive(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, archiveFileMode)
}

// openArchiveRead opens an existing archive file read-only without following a
// symlink.
func openArchiveRead(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}

// openArchiveReadWrite opens an archive for tail repair without following a
// symlink.
func openArchiveReadWrite(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
}
