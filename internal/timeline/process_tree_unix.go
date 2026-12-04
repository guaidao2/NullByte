//go:build !windows

package timeline

import (
	"os"
	"os/exec"
	"syscall"
)

// configureProcessTree puts the child in its own process group so a timeout can
// signal the whole tree with one negative PID.
func configureProcessTree(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessTree terminates process and everything it spawned in its process
// group. A worker's shell tools start grandchildren that a direct kill does not
// reach.
func killProcessTree(process *os.Process) {
	if process == nil {
		return
	}
	_ = syscall.Kill(-process.Pid, syscall.SIGKILL)
	_ = process.Kill()
}
