//go:build windows

package timeline

import "os"

// Windows has no O_NOFOLLOW equivalent in the standard library. Symlink
// creation normally requires a special privilege here, and every caller does an
// Lstat check (and the archive must be a regular file) before opening; these
// wrappers only keep the same call sites as the Unix build.
func openArchiveAppend(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, archiveFileMode)
}

func openArchiveExclusive(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, archiveFileMode)
}

func openArchiveRead(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY, 0)
}

func openArchiveReadWrite(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR, 0)
}
