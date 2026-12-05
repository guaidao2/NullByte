package timeline

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// archiveLockTimeout bounds how long one append waits for another process that
// is writing the same archive.
const archiveLockTimeout = 5 * time.Second

// archiveLockStaleAfter lets a lock left by a crashed process be reclaimed.
const archiveLockStaleAfter = 60 * time.Second

// lockArchiveFile serializes archive appends across processes with an
// O_CREATE|O_EXCL lock file next to the archive. The in-process per-path mutex
// remains the primary serializer; this only covers a second NullByte process
// (CLI plus server) appending to the same run.
func lockArchiveFile(path string) (func(), error) {
	lockPath := path + ".lock"
	deadline := time.Now().Add(archiveLockTimeout)
	for {
		file, err := openArchiveExclusive(lockPath)
		if err == nil {
			_ = file.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("timeline: lock session archive: %w", err)
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > archiveLockStaleAfter {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timeline: session archive is locked by another process")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
