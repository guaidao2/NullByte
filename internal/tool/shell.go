package tool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ShellResult is the structured result of one shell execution. Stdout and
// Stderr are never merged: a consumer that needs stream counts, an exit code or
// a hash of the raw bytes must not have to split a combined blob.
type ShellResult struct {
	Stdout string
	Stderr string
	Exit   int
	// TimedOut reports the tool's own hard deadline. The process tree is killed
	// before this is set, so a stuck command cannot keep running.
	TimedOut        bool
	TimeoutSeconds  int
	StdoutBytes     int64
	StderrBytes     int64
	StdoutTruncated bool
	StderrTruncated bool
	// RawSHA256 hashes the complete raw stdout followed by the complete raw
	// stderr, even when the retained text is truncated. The two streams are
	// separated by a NUL frame so the same bytes in different streams do not
	// collide.
	RawSHA256 string
	// RawStdout/RawStderr are the complete pre-truncation streams, populated
	// only when the caller opts in through WithRawShellCapture (a forensic run).
	// RawStdoutTruncated/RawStderrTruncated report that even the raw capture cap
	// was exceeded, so a caller can never claim byte-complete output falsely.
	RawStdout          []byte
	RawStderr          []byte
	RawCaptured        bool
	RawStdoutTruncated bool
	RawStderrTruncated bool
}

// Text is the model-facing rendering. It keeps the historical `exit=N` prefix
// and puts stderr in its own labelled section.
func (r ShellResult) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit=%d\n", r.Exit)
	b.WriteString(r.Stdout)
	if r.StdoutTruncated {
		b.WriteString("\n...(stdout truncated)")
	}
	if r.Stderr != "" || r.StderrTruncated {
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteString("\n")
		}
		b.WriteString("[stderr]\n")
		b.WriteString(r.Stderr)
		if r.StderrTruncated {
			b.WriteString("\n...(stderr truncated)")
		}
	}
	if r.TimedOut {
		fmt.Fprintf(&b, "\n[timeout after %ds]", r.TimeoutSeconds)
	}
	return b.String()
}

func execTools(env Env) []Spec {
	return []Spec{shellTool(env)}
}

func shellTool(env Env) Spec {
	return Spec{
		Name:      "shell",
		Dangerous: true,
		Description: "Execute a shell command in the workspace. On Linux uses bash -lc, on Windows uses PowerShell. " +
			"Commands are checked by the automatic policy gate; destructive commands are refused outright. " +
			"Prefer non-interactive commands with a bounded runtime.",
		Parameters: obj(map[string]any{
			"command":        str("Command line to execute."),
			"cwd":            str("Working directory; defaults to the run workspace."),
			"timeoutSeconds": integer("Hard timeout in seconds (default 120, max 1800)."),
		}, "command"),
		Fn: func(ctx context.Context, raw anyArgs) (string, error) {
			var args struct {
				Command        string `json:"command"`
				Cwd            string `json:"cwd"`
				TimeoutSeconds int    `json:"timeoutSeconds"`
			}
			if err := decodeInto(raw, &args); err != nil {
				return "", err
			}
			if strings.TrimSpace(args.Command) == "" {
				return "", errors.New("command is required")
			}
			timeout := args.TimeoutSeconds
			if timeout <= 0 {
				timeout = 120
			}
			if timeout > 1800 {
				timeout = 1800
			}
			dir, err := env.resolve(args.Cwd)
			if err != nil {
				return "", err
			}
			result := runShell(ctx, dir, args.Command, timeout)
			notifyShellObserver(ctx, result)
			return result.Text(), nil
		},
	}
}

// runShell executes one command and returns its streams separately.
func runShell(ctx context.Context, dir, command string, timeoutSeconds int) ShellResult {
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		shell := "powershell"
		if _, err := exec.LookPath("pwsh"); err == nil {
			shell = "pwsh"
		}
		cmd = exec.CommandContext(runCtx, shell, "-NoProfile", "-NonInteractive", "-Command", command)
	} else {
		shell := "/bin/bash"
		if _, err := exec.LookPath("bash"); err != nil {
			shell = "/bin/sh"
		}
		cmd = exec.CommandContext(runCtx, shell, "-lc", command)
	}
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	// CommandContext's default Cancel only kills the direct shell. Replace it
	// with a process-group/tree cancellation so stopped or forked children
	// cannot outlive a timeout. Normal exit never invokes Cancel.
	configureShellCommand(cmd)
	cmd.Cancel = func() error { return cancelShellTree(cmd) }
	stdout := newStreamCapture(200_000)
	stderr := newStreamCapture(200_000)
	if rawShellCapture(ctx) {
		stdout.enableRaw(maxRawStreamBytes)
		stderr.enableRaw(maxRawStreamBytes)
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	result := ShellResult{
		Stdout: stdout.String(), Stderr: stderr.String(),
		StdoutBytes: stdout.total, StderrBytes: stderr.total,
		StdoutTruncated: stdout.truncated, StderrTruncated: stderr.truncated,
		RawSHA256:      combinedStreamHash(stdout.digest(), stderr.digest()),
		TimeoutSeconds: timeoutSeconds,
	}
	if stdout.hasRaw() || stderr.hasRaw() {
		result.RawCaptured = true
		result.RawStdout = stdout.rawBytes()
		result.RawStderr = stderr.rawBytes()
		result.RawStdoutTruncated = stdout.rawWasTruncated()
		result.RawStderrTruncated = stderr.rawWasTruncated()
	}
	contextErr := runCtx.Err()
	if errors.Is(err, exec.ErrWaitDelay) && contextErr == nil {
		// A background child exited 0 while holding inherited pipes; the
		// command itself succeeded. Never mask ErrWaitDelay after a
		// timeout/cancel: that path must stay a failure.
		err = nil
	}
	if err != nil {
		var exitErr *exec.ExitError
		switch {
		case errors.Is(contextErr, context.DeadlineExceeded):
			// The context killed the tree; even if Wait reports ErrWaitDelay
			// or a signal exit, this is a timeout for the caller.
			result.Exit = -1
			result.TimedOut = true
		case errors.As(err, &exitErr):
			result.Exit = exitErr.ExitCode()
		default:
			result.Exit = -1
			if result.Stderr != "" && !strings.HasSuffix(result.Stderr, "\n") {
				result.Stderr += "\n"
			}
			result.Stderr += "[exec error] " + err.Error()
		}
	}
	return result
}

// combinedStreamHash hashes the full stdout and full stderr digests with a
// frame between them, so truncation never changes the identity of the raw
// output and the two streams cannot be confused.
func combinedStreamHash(stdout, stderr string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("stdout:"))
	_, _ = h.Write([]byte(stdout))
	_, _ = h.Write([]byte("\x00stderr:"))
	_, _ = h.Write([]byte(stderr))
	return hex.EncodeToString(h.Sum(nil))
}

// ShellObserver receives the structured result of a shell tool call. It is
// installed through the context by a worker that needs exit/stream metadata
// without parsing the model-facing text.
type ShellObserver func(ShellResult)

type shellObserverKey struct{}

type rawShellCaptureKey struct{}

// maxRawStreamBytes bounds how much of one shell stream a forensic run keeps in
// memory before it is handed to the parent. Beyond this the raw file is marked
// truncated instead of letting a runaway command exhaust memory.
const maxRawStreamBytes = 32 << 20

// WithRawShellCapture makes runShell retain the full stdout/stderr in
// ShellResult in addition to the normal model-facing clips. Only a forensic run
// with an archive enables it.
func WithRawShellCapture(ctx context.Context) context.Context {
	return context.WithValue(ctx, rawShellCaptureKey{}, true)
}

func rawShellCapture(ctx context.Context) bool {
	enabled, _ := ctx.Value(rawShellCaptureKey{}).(bool)
	return enabled
}

// WithShellObserver attaches an observer to ctx. A nil observer removes it.
func WithShellObserver(ctx context.Context, observer ShellObserver) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, shellObserverKey{}, observer)
}

// ChainShellObserver adds an observer without replacing one already installed
// by an outer layer. The runner uses it for the forensic archive while the
// worker executor still needs its own observation; both must see the result.
func ChainShellObserver(ctx context.Context, observer ShellObserver) context.Context {
	if observer == nil {
		return ctx
	}
	if existing, _ := ctx.Value(shellObserverKey{}).(ShellObserver); existing != nil {
		return WithShellObserver(ctx, func(result ShellResult) {
			existing(result)
			observer(result)
		})
	}
	return WithShellObserver(ctx, observer)
}

func notifyShellObserver(ctx context.Context, result ShellResult) {
	observer, _ := ctx.Value(shellObserverKey{}).(ShellObserver)
	if observer != nil {
		observer(result)
	}
}

// streamCapture keeps at most limit bytes while counting and hashing every
// byte it receives. It always reports a full write so the child never blocks.
// When rawLimit is positive it also retains up to that many raw bytes for a
// forensic archive.
type streamCapture struct {
	buf       bytes.Buffer
	limit     int
	total     int64
	truncated bool
	hasher    hash.Hash
	mu        sync.Mutex

	raw          bytes.Buffer
	rawLimit     int
	rawTruncated bool
}

func newStreamCapture(limit int) *streamCapture {
	return &streamCapture{limit: limit, hasher: sha256.New()}
}

func (c *streamCapture) enableRaw(limit int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rawLimit = limit
}

func (c *streamCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total += int64(len(p))
	_, _ = c.hasher.Write(p)
	if c.rawLimit > 0 {
		remaining := c.rawLimit - c.raw.Len()
		if remaining <= 0 {
			c.rawTruncated = true
		} else if len(p) > remaining {
			_, _ = c.raw.Write(p[:remaining])
			c.rawTruncated = true
		} else {
			_, _ = c.raw.Write(p)
		}
	}
	if c.limit <= 0 {
		c.limit = 200_000
	}
	remaining := c.limit - c.buf.Len()
	if remaining <= 0 {
		c.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = c.buf.Write(p[:remaining])
		c.truncated = true
	} else {
		_, _ = c.buf.Write(p)
	}
	return len(p), nil
}

func (c *streamCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *streamCapture) digest() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return hex.EncodeToString(c.hasher.Sum(nil))
}

func (c *streamCapture) hasRaw() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rawLimit > 0
}

func (c *streamCapture) rawBytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]byte, c.raw.Len())
	copy(out, c.raw.Bytes())
	return out
}

func (c *streamCapture) rawWasTruncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rawTruncated
}

type anyArgs = []byte

func decodeInto(raw anyArgs, v any) error {
	if len(raw) == 0 {
		return nil
	}
	return jsonUnmarshal(raw, v)
}

// cappedBuffer remains for callers that still need a single combined stream
// (the worker process log). It keeps child output bounded while reporting a
// full write so the child never blocks on a full pipe.
type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit <= 0 {
		c.limit = 200_000
	}
	remaining := c.limit - c.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = c.buf.Write(p[:remaining])
			c.truncated = true
		} else {
			_, _ = c.buf.Write(p)
		}
	} else {
		c.truncated = true
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string { return c.buf.String() }
