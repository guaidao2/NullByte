package timeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestProcessWorkerTimeoutKillsProcessTree verifies the 30-minute-class
// timeout is a real boundary: a worker's own shell children must not keep
// running (and writing markers) after the assignment was marked failed.
func TestProcessWorkerTimeoutKillsProcessTree(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "survived.txt")
	worker := helperWorker(t, "spawn")
	worker.Timeout = 700 * time.Millisecond
	worker.Env = append(worker.Env, "NULLBYTE_PROCESS_TREE_MARKER="+marker)

	start := time.Now()
	_, err := worker.Run(context.Background(), WorkerInput{
		Assignment: Assignment{ID: "assign-1", Target: "t", Objective: "o"},
	})
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if !errors.Is(err, ErrWorkerProcess) {
		t.Fatalf("err = %v, want ErrWorkerProcess", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("timeout not enforced promptly: %s", elapsed)
	}
	// The grandchild writes its marker ~3s after start.
	time.Sleep(4 * time.Second)
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("grandchild survived the worker timeout and wrote its marker")
	}
}
