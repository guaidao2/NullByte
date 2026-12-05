//go:build !windows

package tool

import (
	"fmt"
	"os"
	"syscall"
)

// writeFileNoFollow writes a file without following a final-component symlink.
// The caller already resolved the workspace-relative path; this is the last
// line of defence against a symlink swapped in between resolution and write.
func writeFileNoFollow(path string, data []byte, perm os.FileMode) error {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", path)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}
