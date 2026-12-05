//go:build windows

package tool

import (
	"fmt"
	"os"
)

// writeFileNoFollow keeps the Windows fallback: Lstat then a normal write.
// Windows symlink creation is privileged and O_NOFOLLOW is not available in
// the standard library.
func writeFileNoFollow(path string, data []byte, perm os.FileMode) error {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", path)
	}
	return os.WriteFile(path, data, perm)
}
