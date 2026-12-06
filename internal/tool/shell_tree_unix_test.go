//go:build !windows

package tool

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// waitForProcessGroupGone waits until no member of pgid remains (ESRCH).
func waitForProcessGroupGone(t *testing.T, pgid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-pgid, 0); err == syscall.ESRCH {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("process group %d still has members after the timeout kill", pgid)
}

// A stopped shell (kill -STOP) cannot handle SIGTERM; the whole group must be
// SIGKILLed after the grace period and runShell must report a timeout.
func TestRunShellTimeoutKillsStoppedProcessGroup(t *testing.T) {
	env := newEnv(t)
	pidFile := filepath.Join(env.Workspace, "shell.pid")
	command := fmt.Sprintf("echo $$ > %q; kill -STOP $$; sleep 60", pidFile)
	started := time.Now()
	result := runShell(context.Background(), env.Workspace, command, 1)
	elapsed := time.Since(started)
	if !result.TimedOut || result.Exit != -1 {
		t.Fatalf("stopped shell result: timedOut=%v exit=%d", result.TimedOut, result.Exit)
	}
	if !strings.Contains(result.Text(), "[timeout after 1s]") {
		t.Fatalf("timeout text missing: %q", result.Text())
	}
	if elapsed > 6*time.Second {
		t.Fatalf("timeout kill took %s, want a few seconds", elapsed)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read shell pid: %v", err)
	}
	pgid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse shell pid: %v", err)
	}
	waitForProcessGroupGone(t, pgid)
}

// A normal exit must not kill a nohup background child (nohup semantics stay).
func TestRunShellNormalExitKeepsBackgroundChild(t *testing.T) {
	env := newEnv(t)
	pidFile := filepath.Join(env.Workspace, "child.pid")
	command := fmt.Sprintf("nohup sleep 30 >/dev/null 2>&1 & echo $! > %q; echo ok", pidFile)
	started := time.Now()
	result := runShell(context.Background(), env.Workspace, command, 2)
	elapsed := time.Since(started)
	if result.TimedOut || result.Exit != 0 {
		t.Fatalf("nohup result: timedOut=%v exit=%d stderr=%q", result.TimedOut, result.Exit, result.Stderr)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("nohup command took %s, want an immediate return", elapsed)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse child pid: %v", err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("background child was killed on normal exit: %v", err)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

// A background process that escaped the process group (setsid) but inherited
// stdout/stderr keeps the pipes open until WaitDelay. That WaitDelay must not
// turn a timeout into a success: ErrWaitDelay may only be cleared when the
// context was not canceled.
func TestRunShellTimeoutWithEscapedPipeHolder(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not available")
	}
	env := newEnv(t)
	pidFile := filepath.Join(env.Workspace, "escaped.pid")
	command := fmt.Sprintf("setsid sh -c 'echo $$ > %s; exec sleep 30' & echo started", pidFile)
	started := time.Now()
	result := runShell(context.Background(), env.Workspace, command, 1)
	elapsed := time.Since(started)
	if !result.TimedOut || result.Exit != -1 {
		t.Fatalf("escaped-pipe timeout result: timedOut=%v exit=%d stderr=%q", result.TimedOut, result.Exit, result.Stderr)
	}
	if !strings.Contains(result.Text(), "[timeout after 1s]") {
		t.Fatalf("timeout text missing: %q", result.Text())
	}
	if elapsed > 6*time.Second {
		t.Fatalf("timeout took %s, want a few seconds", elapsed)
	}
	if raw, err := os.ReadFile(pidFile); err == nil {
		if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw))); parseErr == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// With a fresh session there is no controlling terminal, so /dev/tty cannot
// stop the command with SIGTTIN. Without Setsid this command hangs.
func TestRunShellHasNoControllingTerminal(t *testing.T) {
	env := newEnv(t)
	started := time.Now()
	result := runShell(context.Background(), env.Workspace,
		`dd if=/dev/tty bs=1 count=1 2>/dev/null || true`, 1)
	elapsed := time.Since(started)
	if result.TimedOut {
		t.Fatalf("/dev/tty command was stopped/hung and hit the timeout: %+v", result)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("/dev/tty command took %s, want an immediate return", elapsed)
	}
}
