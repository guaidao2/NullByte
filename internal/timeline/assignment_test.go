package timeline

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestCancelRunFailsOpenAssignments(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "a", Objective: "one"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "b", Objective: "two"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tl.ClaimAssignment(ctx, runID, "worker-a"); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	failed, err := tl.CancelRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if failed != 2 {
		t.Fatalf("canceled = %d, want 2", failed)
	}
	pending, _ := tl.Assignments(ctx, runID, AssignmentPending)
	running, _ := tl.Assignments(ctx, runID, AssignmentRunning)
	if len(pending) != 0 || len(running) != 0 {
		t.Fatalf("open after cancel: pending=%d running=%d", len(pending), len(running))
	}
	failedList, _ := tl.Assignments(ctx, runID, AssignmentFailed)
	if len(failedList) != 2 {
		t.Fatalf("failed = %+v", failedList)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventRunCanceled, EventAssignmentFailed}})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("cancel events = %+v, want 2 assignment_failed + 1 run_canceled", events)
	}
}

func TestHeartbeatAssignmentRefreshesLease(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Objective: "work"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tl.ClaimAssignment(ctx, runID, "w"); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if err := tl.HeartbeatAssignment(ctx, assignment.ID, "w"); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if err := tl.HeartbeatAssignment(ctx, assignment.ID, "someone-else"); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign heartbeat = %v, want conflict", err)
	}
	if err := tl.CompleteAssignment(ctx, assignment.ID, "w", "done"); err != nil {
		t.Fatal(err)
	}
	if err := tl.HeartbeatAssignment(ctx, assignment.ID, "w"); !errors.Is(err, ErrConflict) {
		t.Fatalf("completed heartbeat = %v, want conflict", err)
	}
}

func TestHeartbeatGoroutineRefreshesLease(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Objective: "slow work"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tl.ClaimAssignment(ctx, runID, "w"); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	// Backdate the claim so a stale lease would be reclaimed.
	old := time.Now().Add(-DefaultAssignmentLease - time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := tl.st.DB.Exec(`UPDATE timeline_assignments SET claimed_at=? WHERE id=?`, old, assignment.ID); err != nil {
		t.Fatal(err)
	}
	service := &WorkerService{Store: tl, HeartbeatInterval: 20 * time.Millisecond}
	stop := service.startHeartbeat(ctx, assignment.ID, "w", nil)
	time.Sleep(150 * time.Millisecond)
	stop()

	var claimed string
	if err := tl.st.DB.QueryRow(`SELECT claimed_at FROM timeline_assignments WHERE id=?`, assignment.ID).Scan(&claimed); err != nil {
		t.Fatal(err)
	}
	if claimed == old || claimed == "" {
		t.Fatalf("heartbeat did not refresh claimed_at (still %q)", claimed)
	}
	if claimed <= old {
		t.Fatalf("claimed_at %q not newer than backdated %q", claimed, old)
	}
}

func TestConcurrentAssignDedupes(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "t", Objective: "same"}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent assign: %v", err)
	}
	list, err := tl.Assignments(ctx, runID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("concurrent assign created %d rows, want 1", len(list))
	}
}

func TestOpenAssignmentUniqueIndexRejectsDuplicate(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "same", Objective: "same"}); err != nil {
		t.Fatal(err)
	}
	_, err := tl.st.DB.Exec(`INSERT INTO timeline_assignments
		(id, run_id, target, objective, context, status, worker, claimed_at, created_at, updated_at)
		VALUES ('duplicate-open', ?, ?, ?, '', ?, '', '', ?, ?)`,
		runID, "same", "same", AssignmentPending, now(), now())
	if err == nil {
		t.Fatal("a duplicate open assignment must be rejected by the partial unique index")
	}
}

func TestHeartbeatConflictCancelsWorker(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Objective: "slow work"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tl.ClaimAssignment(ctx, runID, "w"); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	service := &WorkerService{Store: tl, HeartbeatInterval: 20 * time.Millisecond}
	lost := make(chan struct{})
	stop := service.startHeartbeat(ctx, assignment.ID, "w", func() { close(lost) })
	defer stop()
	if err := tl.CompleteAssignment(ctx, assignment.ID, "w", "done"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lost:
	case <-time.After(2 * time.Second):
		t.Fatal("a lost lease must cancel the worker instead of being ignored")
	}
}
