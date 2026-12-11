package timeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultProcessTimeout is no longer a default: a worker is never killed on a
// timer unless the operator explicitly configures one. The platform's own
// round boundary is the external deadline; inside NullByte the run reports a
// stall and lets the planner decide. Kept as a named reference for callers that
// want the old 30-minute policy; no runtime path uses it implicitly.
const DefaultProcessTimeout = 30 * time.Minute

// maxWorkerOutput bounds the captured stdout/stderr. A child that logs a huge
// amount must not make the dispatcher allocate without limit.
const maxWorkerOutput = 64 << 10

// archiveIngestTimeout bounds the base drain wait after the worker exits. The
// actual timeout scales with the bytes already ingested (and is capped) because
// a large but healthy archive can still be in flight when the child exits.
const (
	archiveIngestTimeout    = 2 * time.Second
	archiveDrainMax         = 30 * time.Second
	archiveDrainBytesPerSec = 8 << 20
)

func archiveDrainTimeout(bytes int64) time.Duration {
	if bytes < 0 {
		bytes = 0
	}
	timeout := archiveIngestTimeout + time.Duration(bytes/archiveDrainBytesPerSec)*time.Second
	if timeout > archiveDrainMax {
		timeout = archiveDrainMax
	}
	return timeout
}

// WorkerEventsName is the child's JSONL side channel for tool observations.
const WorkerEventsName = "tool-events.jsonl"

// ErrWorkerProcess marks a child-process failure (crash, timeout, missing or
// invalid result file). It is infrastructure, not a fact about the target.
var ErrWorkerProcess = errors.New("timeline: worker process failed")

// WorkerTaskName and WorkerResultName are the two files of the on-disk
// contract between the dispatcher and one `timeline-worker` child process.
const (
	WorkerTaskName   = "task.json"
	WorkerResultName = "result.json"
)

// WorkerTaskFile is what the dispatcher writes before starting a child. The
// child reloads config/store/provider from ConfigPath/DataDir and runs exactly
// one assignment; it never starts an HTTP server.
type WorkerTaskFile struct {
	// ConfigPath is the instance config the parent loaded, so the child
	// resolves the same providers instead of guessing.
	ConfigPath string `json:"configPath,omitempty"`
	// DataDir overrides the store location the child would otherwise load.
	DataDir string `json:"dataDir,omitempty"`
	// Workspace overrides the workspace root the child would otherwise load.
	Workspace string `json:"workspace,omitempty"`
	// WorkerID is the caller that claimed the assignment (audit/author only).
	WorkerID string `json:"workerId,omitempty"`
	// ArchiveToStdout asks the child to stream raw archive records over its
	// stdout. There is no path the worker could delete, truncate or replace:
	// the parent owns the read end and the authoritative file.
	ArchiveToStdout bool `json:"archiveToStdout,omitempty"`
	// Conclude asks the child to summarize a failed assignment without tools.
	Conclude bool `json:"conclude,omitempty"`
	// Failure is the parent-side error that triggered conclude.
	Failure string `json:"failure,omitempty"`
	// ConcludeSteps caps conclude's read-only tool rounds. 0 means no cap.
	ConcludeSteps int `json:"concludeSteps,omitempty"`
	// Observations is the bounded subtimeline tail the parent collected before
	// starting a conclude child. It is in the task file because a conclusion is
	// a brand-new process: without it the model sees only WorkerInput and the
	// failure text, and can only answer "timed out, no raw evidence".
	Observations []string `json:"observations,omitempty"`
	// EventLog is the child's append-only JSONL tool-event side channel. It
	// lives in the scratch dir so the agent cannot read or forge it from its
	// workspace.
	EventLog string `json:"eventLog,omitempty"`
	// Input is the read-only state the worker is allowed to see.
	Input WorkerInput `json:"input"`
}

// ProcessWorker runs every assignment in a real child process instead of
// in-process. The LLM/tool loop of one assignment therefore cannot share
// memory, panics or deadlines with the HTTP server that dispatched it.
//
// The child is the same binary started as `timeline-worker --task … --result …`;
// the task and result files live in a scratch directory outside the worker's
// workspace so the agent can neither read its own instructions file nor forge
// its result.
type ProcessWorker struct {
	// ConfigPath is written into the task file so the child loads the same
	// configuration. Empty lets the child resolve it on its own.
	ConfigPath string
	// DataDir and Workspace are written into the task file so the child opens
	// the same store and workspace.
	DataDir   string
	Workspace string
	// WorkerID is recorded in the task file (diagnostics only).
	WorkerID string
	// ArchiveDir is the server-owned archive directory this worker's records
	// are appended to by the parent. It is deliberately not written into the
	// task file. Empty means the run opted out: no archive is created.
	ArchiveDir string

	// Binary is the executable to start; empty uses the current process image.
	Binary string
	// Dir is the child's working directory; empty inherits the parent's.
	Dir string
	// Scratch is the parent directory of the per-task scratch dir; empty uses
	// the OS temp dir. It is ignored (and the OS temp dir used) when it points
	// inside Workspace.
	Scratch string
	// Timeout bounds one child run when explicitly configured. Zero (the
	// default) means no handler-side deadline at all: the worker is only
	// stopped by an external cancel (user stop, platform round end). The
	// server sets it from the runtime hard-timeout knobs.
	Timeout time.Duration
	// ConcludeSteps is passed to conclude children; 0 means no round cap.
	ConcludeSteps int
	// Env is appended to the inherited environment.
	Env []string
	// Args builds the child arguments for one task. Nil uses the shipped
	// `timeline-worker --task <task> --result <result>` subcommand.
	Args func(taskPath, resultPath string) []string
}

var _ Worker = (*ProcessWorker)(nil)
var _ Concluder = (*ProcessWorker)(nil)

// Run writes the task file, executes the child and reads its result.
func (p *ProcessWorker) Run(ctx context.Context, input WorkerInput) (WorkerResult, error) {
	return p.run(ctx, input, false, "")
}

// Conclude starts a second, tool-less child to summarize a failed assignment.
func (p *ProcessWorker) Conclude(ctx context.Context, input WorkerInput, failure string) (WorkerResult, error) {
	return p.run(ctx, input, true, failure)
}

func (p *ProcessWorker) run(ctx context.Context, input WorkerInput, conclude bool, failure string) (WorkerResult, error) {
	if p == nil {
		return WorkerResult{}, fmt.Errorf("timeline: nil process worker")
	}
	dir, err := os.MkdirTemp(p.scratchDir(), "nullbyte-worker-")
	if err != nil {
		return WorkerResult{}, fmt.Errorf("timeline: worker scratch dir: %w", err)
	}
	defer os.RemoveAll(dir)
	taskPath := filepath.Join(dir, WorkerTaskName)
	resultPath := filepath.Join(dir, WorkerResultName)
	eventsPath := filepath.Join(dir, WorkerEventsName)
	var runArchive *SessionArchive
	if strings.TrimSpace(p.ArchiveDir) != "" {
		sessionArchive, archiveErr := NewSessionArchive(
			filepath.Join(strings.TrimSpace(p.ArchiveDir), SessionArchiveFileName(input.Assignment.ID)))
		if archiveErr != nil {
			// A run that opted into forensics must not silently continue with a
			// dead archive: fail the assignment instead.
			return WorkerResult{}, fmt.Errorf("%w: prepare session archive: %v", ErrWorkerProcess, archiveErr)
		}
		runArchive = sessionArchive
	}
	taskInput := input
	if input.SoftBudget > 0 && !input.SoftBudgetStartedAt.IsZero() {
		taskInput.SoftBudgetRemaining = remainingSoftBudget(input.SoftBudget, input.SoftBudgetStartedAt)
	}
	task, err := json.Marshal(WorkerTaskFile{
		ConfigPath: p.ConfigPath, DataDir: p.DataDir, Workspace: p.Workspace,
		WorkerID: p.WorkerID, ArchiveToStdout: runArchive != nil, Conclude: conclude, Failure: failure,
		ConcludeSteps: p.ConcludeSteps,
		Observations:  input.Observations,
		EventLog:      eventsPath, Input: taskInput,
	})
	if err != nil {
		return WorkerResult{}, fmt.Errorf("timeline: encode worker task: %w", err)
	}
	if err := os.WriteFile(taskPath, task, 0o600); err != nil {
		return WorkerResult{}, fmt.Errorf("timeline: write worker task: %w", err)
	}

	binary := p.Binary
	if binary == "" {
		if binary, err = os.Executable(); err != nil {
			return WorkerResult{}, fmt.Errorf("timeline: locate own binary: %w", err)
		}
	}
	timeout := p.Timeout
	runCtx := ctx
	cancel := func() {}
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		runCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	cmd := exec.Command(binary, p.args(taskPath, resultPath)...)
	cmd.Dir = p.Dir
	cmd.WaitDelay = 5 * time.Second
	configureProcessTree(cmd)
	if len(p.Env) > 0 {
		cmd.Env = append(os.Environ(), p.Env...)
	}
	var output cappedBuffer
	output.limit = maxWorkerOutput
	cmd.Stdout = &output
	cmd.Stderr = &output
	var archiveReader, archiveWriter *os.File
	if runArchive != nil {
		archiveReader, archiveWriter, err = os.Pipe()
		if err != nil {
			return WorkerResult{}, fmt.Errorf("%w: archive pipe: %v", ErrWorkerProcess, err)
		}
		cmd.Stdout = archiveWriter
	}
	started := time.Now()
	if err := cmd.Start(); err != nil {
		if archiveReader != nil {
			_ = archiveReader.Close()
		}
		if archiveWriter != nil {
			_ = archiveWriter.Close()
		}
		// Tagged like every other child-process failure so the dispatcher
		// records assignment_failed and moves on instead of aborting the run.
		return WorkerResult{}, fmt.Errorf("%w: start worker: %v", ErrWorkerProcess, err)
	}
	if archiveWriter != nil {
		_ = archiveWriter.Close()
	}
	type ingestResult struct {
		count    int64
		complete bool
		err      error
	}
	var ingestCh chan ingestResult
	var ingestedBytes atomic.Int64
	if runArchive != nil {
		ingestCh = make(chan ingestResult, 1)
		go func() {
			count, complete, readErr := readArchivePipeTracked(archiveReader, runArchive, &ingestedBytes)
			if readErr != nil || !complete {
				// Unblock a child that is still writing to stdout: it gets a
				// broken pipe instead of filling the kernel buffer forever.
				_ = archiveReader.Close()
			}
			ingestCh <- ingestResult{count: count, complete: complete, err: readErr}
		}()
		defer func() {
			if archiveReader != nil {
				_ = archiveReader.Close()
			}
		}()
	}
	// Tool observations stream out of the child through a JSONL side channel;
	// the dispatcher turns them into subtimeline rows and SSE frames. The tail
	// stops before the scratch dir is removed.
	stopTail := tailToolEvents(runCtx, eventsPath, func(event ToolEvent) {
		reportToolEvent(ctx, event)
	})
	defer stopTail()
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	var waitErr error
	var ingest ingestResult
	haveIngest := false
	select {
	case waitErr = <-waited:
	case ingest = <-ingestCh:
		haveIngest = true
		if ingest.err != nil || !ingest.complete {
			// The archive stream failed while the child may still be running.
			// Kill it so it cannot block on a full stdout pipe.
			killProcessTree(cmd.Process)
		}
		waitErr = <-waited
	case <-runCtx.Done():
		// Kill the whole process tree: the worker's shell tools spawn their
		// own children, and a timeout that only kills the direct child leaves
		// scans running against the target after the assignment failed.
		killProcessTree(cmd.Process)
		waitErr = <-waited
	}
	if ingestCh != nil && !haveIngest {
		select {
		case ingest = <-ingestCh:
			haveIngest = true
		case <-time.After(archiveDrainTimeout(ingestedBytes.Load())):
			// A background process can inherit the stdout fd and keep the read
			// end open after the worker exits. Never wait forever on it; the
			// wait scales with the bytes already ingested.
			_ = archiveReader.Close()
			haveIngest = true
			ingest = ingestResult{err: fmt.Errorf("archive pipe did not drain within %s", archiveDrainTimeout(ingestedBytes.Load()))}
		case <-runCtx.Done():
			_ = archiveReader.Close()
			haveIngest = true
			ingest = ingestResult{err: fmt.Errorf("archive pipe canceled before it drained")}
		}
	}
	var archiveErr error
	if haveIngest {
		archiveErr = ingest.err
		if archiveErr == nil && !ingest.complete {
			archiveErr = fmt.Errorf("archive stream ended without the completion marker after %d records", ingest.count)
		}
		if archiveErr != nil {
			markArchiveIncomplete(filepath.Dir(runArchive.Path()), archiveErr.Error())
		}
	}
	// A clean child must have delivered every archive record. A killed/errored
	// child is already failing; the archive is still marked incomplete so an
	// export cannot claim completeness.
	if waitErr == nil && archiveErr != nil {
		return WorkerResult{}, fmt.Errorf("%w: %v", ErrWorkerProcess, archiveErr)
	}
	// Only a non-nil wait error can be a timeout/cancel. If the child exited
	// cleanly, a deadline that fires in the same instant must not discard the
	// complete result file it already wrote.
	if waitErr != nil {
		if ctxErr := runCtx.Err(); ctxErr != nil {
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				elapsed := time.Since(started).Round(time.Second)
				if elapsed < time.Second {
					elapsed = time.Second
				}
				return WorkerResult{}, fmt.Errorf("timeline: worker timed out after %s: %w%s",
					elapsed, ErrWorkerProcess, outputSuffix(output.String()))
			}
			return WorkerResult{}, fmt.Errorf("%w: worker canceled: %v%s", ErrWorkerProcess, ctxErr, outputSuffix(output.String()))
		}
		return WorkerResult{}, fmt.Errorf("%w: %v%s", ErrWorkerProcess, waitErr, outputSuffix(output.String()))
	}

	data, err := os.ReadFile(resultPath)
	if err != nil {
		return WorkerResult{}, fmt.Errorf("%w: produced no result file: %v%s", ErrWorkerProcess, err, outputSuffix(output.String()))
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return WorkerResult{}, fmt.Errorf("%w: result file is empty%s", ErrWorkerProcess, outputSuffix(output.String()))
	}
	var result WorkerResult
	if err := json.Unmarshal(data, &result); err != nil {
		return WorkerResult{}, fmt.Errorf("%w: invalid worker result: %v", ErrWorkerProcess, err)
	}
	return result, nil
}

// scratchDir returns the parent directory for one task's scratch dir.
func (p *ProcessWorker) scratchDir() string {
	base := strings.TrimSpace(p.Scratch)
	if base == "" || !outsideWorkspace(p.Workspace, base) {
		return os.TempDir()
	}
	return base
}

func (p *ProcessWorker) args(taskPath, resultPath string) []string {
	if p.Args != nil {
		return p.Args(taskPath, resultPath)
	}
	return []string{"timeline-worker", "--task", taskPath, "--result", resultPath}
}

// cappedBuffer captures output up to limit bytes and silently discards the
// rest. It still reports a full write so the child is not blocked on a short
// pipe.
type cappedBuffer struct {
	bytes.Buffer
	mu    sync.Mutex
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return len(p), nil
	}
	remaining := b.limit - b.Len()
	if remaining <= 0 {
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.Buffer.Write(p[:remaining])
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// outsideWorkspace reports whether dir is outside workspace. Unknown paths are
// treated as outside so the caller still gets a working scratch dir.
func outsideWorkspace(workspace, dir string) bool {
	if strings.TrimSpace(workspace) == "" || strings.TrimSpace(dir) == "" {
		return true
	}
	ws, err := filepath.Abs(workspace)
	if err != nil {
		return true
	}
	target, err := filepath.Abs(dir)
	if err != nil {
		return true
	}
	rel, err := filepath.Rel(ws, target)
	if err != nil {
		return true
	}
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// tailToolEvents follows the child's JSONL side channel and emits each
// complete decoded line. It is deliberately simple: the file is small, bounded
// by the subtimeline retention, and only one writer exists. The returned stop
// function drains the remaining lines and waits for the reader to exit.
func tailToolEvents(ctx context.Context, path string, emit func(ToolEvent)) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var offset int64
		var remainder []byte
		read := func() {
			data, err := os.ReadFile(path)
			if err != nil {
				return
			}
			if int64(len(data)) <= offset {
				return
			}
			chunk := append(remainder, data[offset:]...)
			offset = int64(len(data))
			lines := bytes.Split(chunk, []byte("\n"))
			remainder = lines[len(lines)-1]
			for _, line := range lines[:len(lines)-1] {
				line = bytes.TrimSpace(line)
				if len(line) == 0 {
					continue
				}
				var event ToolEvent
				if err := json.Unmarshal(line, &event); err != nil {
					continue
				}
				if emit != nil {
					emit(event)
				}
			}
		}
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				read()
				return
			case <-ctx.Done():
				read()
				return
			case <-ticker.C:
				read()
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// tailWorkerArchive was replaced by readArchivePipe: archive records now travel
// over an inherited stdout pipe, so there is no worker-writable file to tail.

func outputSuffix(out string) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return ""
	}
	const limit = 2000
	if len(out) > limit {
		out = "…" + out[len(out)-limit:]
	}
	return ": " + out
}
