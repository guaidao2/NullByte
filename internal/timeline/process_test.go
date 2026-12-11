package timeline

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
)

// TestProcessWorkerHelper is the body of the fake child process used by the
// tests below. A normal `go test` run skips it; ProcessWorker starts the test
// binary with NULLBYTE_PROCESS_WORKER_HELPER=1 so this becomes a real
// separate process that reads the task file and writes the result file.
func TestProcessWorkerHelper(t *testing.T) {
	if os.Getenv("NULLBYTE_PROCESS_WORKER_HELPER") != "1" {
		t.Skip("helper process only")
	}
	taskPath, resultPath := helperPaths()
	if taskPath == "" || resultPath == "" {
		os.Exit(2)
	}
	data, err := os.ReadFile(taskPath)
	if err != nil {
		os.Exit(3)
	}
	var task WorkerTaskFile
	if err := json.Unmarshal(data, &task); err != nil {
		os.Exit(4)
	}
	// The task/result files must never sit inside the worker's workspace.
	if !outsideWorkspace(task.Workspace, taskPath) || !outsideWorkspace(task.Workspace, resultPath) {
		os.Exit(8)
	}
	switch os.Getenv("NULLBYTE_PROCESS_WORKER_MODE") {
	case "none":
		return
	case "garbage":
		_ = os.WriteFile(resultPath, []byte("{not json"), 0o600)
		return
	case "fail":
		os.Exit(7)
	case "hang":
		time.Sleep(30 * time.Second)
		return
	case "slow":
		// Used to prove that no handler-side timeout fires by default: the
		// child takes 1.2s and must still be allowed to finish normally. It
		// then falls through to write a normal result.
		time.Sleep(1200 * time.Millisecond)
	case "archive":
		// The child only knows that stdout carries archive records; it never
		// receives the authoritative archive directory.
		if !task.ArchiveToStdout || strings.Contains(string(data), "archives") || strings.Contains(string(data), "archiveLog") {
			os.Exit(13)
		}
		side := NewSidecarArchive(os.Stdout)
		side.LLM("worker",
			llm.Request{Model: "test-model"},
			llm.Response{Content: "CHILD-ARCHIVE-MARKER", Reasoning: "child-reasoning"}, nil, time.Millisecond)
		if err := side.Close(); err != nil {
			os.Exit(14)
		}
	case "leak":
		// A background process inherits the archive stdout fd and keeps it open
		// after this worker exits. The parent must time out its drain wait.
		var background *exec.Cmd
		if runtime.GOOS == "windows" {
			background = exec.Command("cmd", "/c", "timeout", "/t", "10", "/nobreak")
		} else {
			background = exec.Command("sleep", "10")
		}
		background.Stdout = os.Stdout
		if err := background.Start(); err != nil {
			os.Exit(15)
		}
	case "cwd":
		// Prove the dispatcher starts the child in the run's workspace.
		cwd, err := os.Getwd()
		if err != nil {
			os.Exit(11)
		}
		if err := os.WriteFile(filepath.Join(cwd, "cwd-marker.txt"), []byte(cwd), 0o600); err != nil {
			os.Exit(12)
		}
	case "spawn":
		// Start a grandchild that writes a marker after a few seconds, then
		// hang. If the dispatcher only kills the direct child, the marker will
		// still appear after the timeout.
		marker := os.Getenv("NULLBYTE_PROCESS_TREE_MARKER")
		if marker == "" {
			os.Exit(10)
		}
		var child *exec.Cmd
		if runtime.GOOS == "windows" {
			child = exec.Command("cmd", "/c", `ping -n 4 127.0.0.1 > nul & echo survived > "`+marker+`"`)
		} else {
			child = exec.Command("sh", "-c", "sleep 2; echo survived > '"+marker+"'")
		}
		if err := child.Start(); err != nil {
			os.Exit(9)
		}
		time.Sleep(30 * time.Second)
		return
	case "big":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), 2*maxWorkerOutput))
	}
	if os.Getenv("NULLBYTE_PROCESS_WORKER_MODE") == "budget" {
		result := WorkerResult{
			Evidence: []EvidenceDraft{{Target: task.Input.Assignment.Target, Summary: "budget", Body: "raw"}},
			Note:     task.Input.SoftBudgetRemaining.String(),
			Done:     true,
		}
		out, err := json.Marshal(result)
		if err != nil {
			os.Exit(5)
		}
		if err := os.WriteFile(resultPath, out, 0o600); err != nil {
			os.Exit(6)
		}
		return
	}
	if task.Conclude {
		result := WorkerResult{
			Findings: []WorkerFinding{{
				Kind: FindingLead, Title: "concluded lead",
				Target: task.Input.Assignment.Target,
			}},
			Note: "concluded: " + task.Failure,
		}
		// Echo the observation digest back so a test can prove the task-file
		// contract carried it into the conclude child.
		if len(task.Observations) > 0 {
			result.Findings = append(result.Findings, WorkerFinding{
				Kind: FindingAsset, Title: task.Observations[0],
				Target: task.Input.Assignment.Target,
			})
		}
		out, err := json.Marshal(result)
		if err != nil {
			os.Exit(5)
		}
		if err := os.WriteFile(resultPath, out, 0o600); err != nil {
			os.Exit(6)
		}
		return
	}
	result := WorkerResult{
		Evidence: []EvidenceDraft{{
			Target:  task.Input.Assignment.Target,
			Summary: "child observed " + task.Input.Assignment.Objective,
			Body:    "raw output",
		}},
		Findings: []WorkerFinding{{
			Kind: FindingResult, Title: "child finding",
			Target: task.Input.Assignment.Target, EvidenceIndexes: []int{0},
		}},
		Note: task.WorkerID,
		Done: true,
	}
	out, err := json.Marshal(result)
	if err != nil {
		os.Exit(5)
	}
	if err := os.WriteFile(resultPath, out, 0o600); err != nil {
		os.Exit(6)
	}
	if os.Getenv("NULLBYTE_PROCESS_WORKER_MODE") == "archive" || os.Getenv("NULLBYTE_PROCESS_WORKER_MODE") == "leak" {
		// The testing framework would print PASS to stdout after this function
		// returns; stdout is the archive pipe in these modes.
		os.Exit(0)
	}
}

// helperPaths reads the task/result paths the parent appended after the
// -test.run flag.
func helperPaths() (string, string) {
	args := os.Args[1:]
	for i, arg := range args {
		if strings.HasPrefix(arg, "-test.run=") && i+2 < len(args) {
			return args[i+1], args[i+2]
		}
	}
	return "", ""
}

func helperWorker(t *testing.T, mode string) *ProcessWorker {
	t.Helper()
	workspace := t.TempDir()
	return &ProcessWorker{
		Workspace: workspace,
		DataDir:   t.TempDir(),
		WorkerID:  "worker-a",
		Timeout:   60 * time.Second,
		Env: []string{
			"NULLBYTE_PROCESS_WORKER_HELPER=1",
			"NULLBYTE_PROCESS_WORKER_MODE=" + mode,
		},
		Args: func(taskPath, resultPath string) []string {
			return []string{"-test.run=TestProcessWorkerHelper", taskPath, resultPath}
		},
	}
}

func testWorkerInput() WorkerInput {
	return WorkerInput{
		Goal:       Goal{Description: "ship it", Acceptance: "green build"},
		Assignment: Assignment{ID: "assign-1", RunID: "run-1", Target: "example.test", Objective: "probe"},
	}
}

func TestProcessWorkerParentOwnsArchive(t *testing.T) {
	worker := helperWorker(t, "archive")
	archiveDir := filepath.Join(t.TempDir(), "archives", "run-1")
	worker.ArchiveDir = archiveDir
	if _, err := worker.Run(context.Background(), testWorkerInput()); err != nil {
		t.Fatalf("process worker: %v", err)
	}
	read, err := ReadSessionArchive(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Verified {
		t.Fatalf("parent archive failed verification: %s", read.VerificationError)
	}
	if len(read.Files) != 1 || !strings.Contains(read.Files[0].Content, "CHILD-ARCHIVE-MARKER") {
		t.Fatalf("parent did not ingest the child records: %+v", read.Files)
	}
}

// A background process that inherited the archive stdout fd must not make the
// dispatcher wait forever for pipe EOF.
func TestProcessWorkerArchivePipeDrainTimeout(t *testing.T) {
	worker := helperWorker(t, "leak")
	worker.ArchiveDir = filepath.Join(t.TempDir(), "archives", "run-leak")
	started := time.Now()
	_, err := worker.Run(context.Background(), testWorkerInput())
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("fd-leaking worker unexpectedly succeeded")
	}
	if elapsed > 9*time.Second {
		t.Fatalf("archive drain took %s; timeout did not bound it", elapsed)
	}
}

func TestProcessWorkerRunsChildAndReadsResult(t *testing.T) {
	worker := helperWorker(t, "")
	result, err := worker.Run(context.Background(), testWorkerInput())
	if err != nil {
		t.Fatalf("process worker: %v", err)
	}
	if !result.Done {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Evidence) != 1 || result.Evidence[0].Target != "example.test" {
		t.Fatalf("evidence = %+v", result.Evidence)
	}
	if !strings.Contains(result.Evidence[0].Summary, "probe") {
		t.Fatalf("child did not see the assignment objective: %+v", result.Evidence)
	}
	if len(result.Findings) != 1 || len(result.Findings[0].EvidenceIndexes) != 1 {
		t.Fatalf("findings = %+v", result.Findings)
	}
	if result.Note != "worker-a" {
		t.Fatalf("note = %q, want the task's worker id", result.Note)
	}
}

func TestProcessWorkerConcludeCarriesFailureWithoutEvidence(t *testing.T) {
	worker := helperWorker(t, "")
	result, err := worker.Conclude(context.Background(), testWorkerInput(), "worker timed out after 30m")
	if err != nil {
		t.Fatalf("process conclude: %v", err)
	}
	if len(result.Evidence) != 0 {
		t.Fatalf("conclude must not produce evidence: %+v", result.Evidence)
	}
	if result.Note != "concluded: worker timed out after 30m" {
		t.Fatalf("note = %q, want the failure text", result.Note)
	}
	if len(result.Findings) != 1 || result.Findings[0].Kind != FindingLead {
		t.Fatalf("findings = %+v", result.Findings)
	}
	if result.Done {
		t.Fatal("conclude must not claim the assignment solved")
	}
}

func TestProcessWorkerConcludeCarriesObservations(t *testing.T) {
	worker := helperWorker(t, "")
	input := testWorkerInput()
	input.Observations = []string{`[shell] args={"command":"nmap -sV 10.0.0.5"} -> 22/tcp open ssh (exit=0)`}
	result, err := worker.Conclude(context.Background(), input, "assignment soft budget exceeded")
	if err != nil {
		t.Fatalf("process conclude: %v", err)
	}
	if len(result.Findings) != 2 {
		t.Fatalf("findings = %+v, want the lead plus the echoed observation asset", result.Findings)
	}
	if result.Findings[1].Kind != FindingAsset || !strings.Contains(result.Findings[1].Title, "nmap -sV") {
		t.Fatalf("observation digest did not reach the child: %+v", result.Findings)
	}
}

func TestProcessWorkerKeepsScratchOutsideWorkspace(t *testing.T) {
	worker := helperWorker(t, "")
	// A scratch dir inside the workspace must be refused; the helper exits 8
	// when the task or result file lands inside it.
	worker.Scratch = filepath.Join(worker.Workspace, "scratch")
	if _, err := worker.Run(context.Background(), testWorkerInput()); err != nil {
		t.Fatalf("scratch must fall back outside the workspace: %v", err)
	}
}

func TestProcessWorkerMissingResultIsError(t *testing.T) {
	worker := helperWorker(t, "none")
	_, err := worker.Run(context.Background(), testWorkerInput())
	if err == nil || !strings.Contains(err.Error(), "no result") {
		t.Fatalf("err = %v, want a missing-result error", err)
	}
}

func TestProcessWorkerInvalidResultIsError(t *testing.T) {
	worker := helperWorker(t, "garbage")
	_, err := worker.Run(context.Background(), testWorkerInput())
	if err == nil || !strings.Contains(err.Error(), "invalid worker result") {
		t.Fatalf("err = %v, want an invalid-result error", err)
	}
}

func TestProcessWorkerChildFailureIsError(t *testing.T) {
	worker := helperWorker(t, "fail")
	_, err := worker.Run(context.Background(), testWorkerInput())
	if err == nil || !strings.Contains(err.Error(), "worker process failed") {
		t.Fatalf("err = %v, want a child-failure error", err)
	}
}

func TestProcessWorkerTimeoutKillsChild(t *testing.T) {
	worker := helperWorker(t, "hang")
	worker.Timeout = 300 * time.Millisecond
	start := time.Now()
	_, err := worker.Run(context.Background(), testWorkerInput())
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a timeout error", err)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("timeout was not enforced, run took %s", elapsed)
	}
}

func TestProcessWorkerWithoutTimeoutWaitsForChild(t *testing.T) {
	// Zero Timeout is the default policy: no handler-side kill. A child that
	// runs longer than a short arbitrary budget must still finish and deliver
	// its result; only an external cancel (or an explicitly configured timeout)
	// may stop it.
	worker := helperWorker(t, "slow")
	worker.Timeout = 0
	start := time.Now()
	result, err := worker.Run(context.Background(), testWorkerInput())
	if err != nil {
		t.Fatalf("default must not impose a timeout: %v", err)
	}
	if !result.Done {
		t.Fatalf("result = %+v", result)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("expected the slow child to run past 1s, took %s", elapsed)
	}
}

func TestProcessWorkerCanceledContext(t *testing.T) {
	worker := helperWorker(t, "hang")
	worker.Timeout = 30 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	if _, err := worker.Run(ctx, testWorkerInput()); err == nil {
		t.Fatal("a canceled context must abort the worker")
	}
}

func TestProcessWorkerDefaultArgs(t *testing.T) {
	worker := &ProcessWorker{}
	got := worker.args("task.json", "result.json")
	want := []string{"timeline-worker", "--task", "task.json", "--result", "result.json"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("args = %v, want %v", got, want)
	}
}

func TestProcessWorkerRunsInConfiguredWorkspaceCwd(t *testing.T) {
	worker := helperWorker(t, "cwd")
	runWorkspace := filepath.Join(worker.Workspace, "run-1")
	if err := os.MkdirAll(runWorkspace, 0o755); err != nil {
		t.Fatal(err)
	}
	worker.Workspace = runWorkspace
	worker.Dir = runWorkspace
	if _, err := worker.Run(context.Background(), testWorkerInput()); err != nil {
		t.Fatalf("process worker: %v", err)
	}
	marker := filepath.Join(runWorkspace, "cwd-marker.txt")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("child did not run in %s: %v", runWorkspace, err)
	}
}

func TestProcessWorkerLargeOutputDoesNotBlock(t *testing.T) {
	worker := helperWorker(t, "big")
	result, err := worker.Run(context.Background(), testWorkerInput())
	if err != nil {
		t.Fatalf("large output must not fail the worker: %v", err)
	}
	if !result.Done {
		t.Fatalf("result = %+v", result)
	}
}

func TestProcessWorkerRecomputesSoftBudgetBeforeSpawn(t *testing.T) {
	worker := helperWorker(t, "budget")
	input := testWorkerInput()
	input.SoftBudget = 200 * time.Millisecond
	input.SoftBudgetStartedAt = time.Now().Add(-195 * time.Millisecond)
	input.SoftBudgetRemaining = 200 * time.Millisecond // stale value from RunOnce
	result, err := worker.Run(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	remaining, err := time.ParseDuration(result.Note)
	if err != nil {
		t.Fatalf("child remaining note = %q: %v", result.Note, err)
	}
	if remaining >= 100*time.Millisecond {
		t.Fatalf("child remaining = %s; spawn delay was not subtracted", remaining)
	}
}
