//go:build windows

package tool

import (
	"os/exec"
	"strconv"
)

// configureShellCommand is a no-op on Windows; the shell already starts in its
// own console/process tree and cancelShellTree uses taskkill /T.
func configureShellCommand(*exec.Cmd) {}

// cancelShellTree terminates the shell and every descendant with taskkill /T
// /F, then guarantees the direct process is gone.
func cancelShellTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	_ = cmd.Process.Kill()
	return nil
}
