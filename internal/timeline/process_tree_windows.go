//go:build windows

package timeline

import (
	"os"
	"os/exec"
	"strconv"
)

// configureProcessTree is a no-op on Windows: process-tree cleanup happens in
// killProcessTree via taskkill /T.
func configureProcessTree(*exec.Cmd) {}

// killProcessTree terminates process and everything it spawned. A worker's
// shell tools start grandchildren that TerminateProcess does not reach, so
// taskkill /T is used first.
func killProcessTree(process *os.Process) {
	if process == nil {
		return
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(process.Pid)).Run()
	_ = process.Kill()
}
