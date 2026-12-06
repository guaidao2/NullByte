//go:build !windows

package tool

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// shellTreeGrace is how long the whole process group gets to exit after
// SIGTERM before SIGKILL is sent unconditionally.
const shellTreeGrace = 2 * time.Second

// configureShellCommand puts the shell in a brand-new session (and therefore
// its own process group, pgid=pid). The new session has no controlling
// terminal, so a tool that opens /dev/tty gets ENXIO instead of being stopped
// by SIGTTIN (the ffuf "T (stopped)" hang). Setpgid and Setsid must not be set
// together; with Setsid the negative-PID group kill below still applies.
func configureShellCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// cancelShellTree terminates the command's whole process group. It sends
// SIGTERM first, waits up to shellTreeGrace (a stopped process may not act on
// TERM), then always sends SIGKILL to the group. Only called on timeout/cancel.
//
// Accepted residual: a child that calls setsid(2) leaves this process group, so
// the negative-PID kill cannot reach it (and if it inherited stdout/stderr it
// can keep the pipes open until WaitDelay). Closing that would require cgroups
// or a supervisor, which is out of scope here.
func cancelShellTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pgid := cmd.Process.Pid
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
	}
	deadline := time.Now().Add(shellTreeGrace)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-pgid, 0); errors.Is(err, syscall.ESRCH) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	return nil
}
