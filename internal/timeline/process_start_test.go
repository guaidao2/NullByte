package timeline

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// A missing/broken worker binary is infrastructure, not a fact. It must carry
// ErrWorkerProcess so the dispatcher records assignment_failed and moves on
// instead of aborting the whole run with a 500.
func TestProcessWorkerStartFailureIsTagged(t *testing.T) {
	worker := helperWorker(t, "none")
	worker.Binary = filepath.Join(t.TempDir(), "nullbyte-missing-binary")
	_, err := worker.Run(context.Background(), WorkerInput{
		Assignment: Assignment{ID: "assign-1", Target: "t", Objective: "o"},
	})
	if err == nil {
		t.Fatal("expected a start failure")
	}
	if !errors.Is(err, ErrWorkerProcess) {
		t.Fatalf("err = %v, want ErrWorkerProcess", err)
	}
}
