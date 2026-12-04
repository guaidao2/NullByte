package tool

import (
	"context"
	"runtime"
	"strings"
	"testing"
)

func TestRunShellKeepsStdoutAndStderrSeparate(t *testing.T) {
	env := newEnv(t)
	command := "echo out; echo err 1>&2"
	if runtime.GOOS == "windows" {
		command = "Write-Output 'out'; [Console]::Error.WriteLine('err')"
	}
	result := runShell(context.Background(), env.Workspace, command, 10)
	if result.Exit != 0 {
		t.Fatalf("exit = %d, stderr = %q", result.Exit, result.Stderr)
	}
	if strings.TrimSpace(result.Stdout) != "out" {
		t.Fatalf("stdout = %q", result.Stdout)
	}
	if strings.TrimSpace(result.Stderr) != "err" {
		t.Fatalf("stderr = %q", result.Stderr)
	}
	if result.StdoutBytes == 0 || result.StderrBytes == 0 {
		t.Fatalf("byte counts = stdout %d stderr %d", result.StdoutBytes, result.StderrBytes)
	}
	if len(result.RawSHA256) != 64 {
		t.Fatalf("raw sha256 = %q", result.RawSHA256)
	}
	text := result.Text()
	if strings.Contains(text, "exit=0\nerr") {
		t.Fatalf("stderr leaked into stdout position: %q", text)
	}
	if !strings.Contains(text, "[stderr]") || !strings.Contains(text, "err") {
		t.Fatalf("stderr section missing: %q", text)
	}
}

func TestRunShellReportsNonZeroExit(t *testing.T) {
	env := newEnv(t)
	command := "exit 7"
	if runtime.GOOS == "windows" {
		command = "exit 7"
	}
	result := runShell(context.Background(), env.Workspace, command, 10)
	if result.Exit != 7 {
		t.Fatalf("exit = %d, want 7", result.Exit)
	}
}
