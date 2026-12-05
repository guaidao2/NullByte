//go:build windows

package timeline

import "os"

// Windows file info does not expose a stable link count through os.FileInfo.
// The Lstat regular-file check remains; the same-user hard-link boundary is a
// documented residual on Windows.
func fileLinkCount(os.FileInfo) uint64 { return 0 }
