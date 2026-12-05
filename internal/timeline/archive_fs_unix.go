//go:build !windows

package timeline

import (
	"os"
	"syscall"
)

// fileLinkCount reports the hard-link count so an archive/raw file linked from
// outside the archive directory is refused (a worker could otherwise point a
// second name at a file it can rewrite).
func fileLinkCount(info os.FileInfo) uint64 {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Nlink)
	}
	return 0
}
