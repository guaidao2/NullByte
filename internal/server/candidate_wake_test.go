package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

type candidatePlanner struct {
	mu    sync.Mutex
	calls int
}

func (p *candidatePlanner) Plan(_ context.Context, _ timeline.PlanInput) (timeline.Plan, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	if call == 1 {
		return timeline.Plan{Assignments: []timeline.AssignmentDraft{{Target: "t", Objective: "blocked work"}}}, nil
	}
	return timeline.Plan{}, nil
}

func (p *candidatePlanner) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type blockingTestWorker struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingTestWorker) Run(ctx context.Context, _ timeline.WorkerInput) (timeline.WorkerResult, error) {
	w.once.Do(func() { close(w.started) })
	select {
	case <-w.release:
		return timeline.WorkerResult{Done: true}, nil
	case <-ctx.Done():
		return timeline.WorkerResult{}, ctx.Err()
	}
}

func startCandidateRun(t *testing.T, srv *Server) (runID string, planner *candidatePlanner, worker *blockingTestWorker, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	run, _, err := srv.store.CreateRun(store.Run{Target: "candidate.test", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := timeline.EnsureGoalForRun(ctx, tstore, run); err != nil {
		t.Fatal(err)
	}
	if _, err := tstore.Append(ctx, timeline.Event{
		RunID: run.ID, Actor: "test", Kind: timeline.EventBootstrapDone, Summary: "done",
	}); err != nil {
		t.Fatal(err)
	}
	planner = &candidatePlanner{}
	worker = &blockingTestWorker{started: make(chan struct{}), release: make(chan struct{})}
	service := &timeline.Service{
		Store:        tstore,
		Orchestrator: &timeline.Orchestrator{Store: tstore, Planner: planner, MaxAssignments: 3},
		Workers:      &timeline.WorkerService{Store: tstore, Worker: worker},
	}
	srv.timelineRuns.Store(run.ID, service)
	done := make(chan struct{})
	go func() {
		_, _, _ = service.Run(ctx, run.ID, "candidate-worker")
		close(done)
	}()
	select {
	case <-worker.started:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("worker never started")
	}
	stop = func() {
		close(worker.release)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("run did not finish")
		}
		srv.timelineRuns.Delete(run.ID)
		cancel()
	}
	return run.ID, planner, worker, stop
}

func waitForCandidatePlanner(t *testing.T, planner *candidatePlanner, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if planner.count() >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("planner calls = %d, want at least %d", planner.count(), want)
}

// A goal candidate event wakes the planner while the worker batch is still
// running; the worker is not canceled and only one planner runs at a time.
func TestGoalCandidateEventWakesPlanner(t *testing.T) {
	srv, _, _ := newTestServer(t, true)
	runID, planner, worker, stop := startCandidateRun(t, srv)
	defer stop()
	if calls := planner.count(); calls != 1 {
		t.Fatalf("initial planner calls = %d, want 1", calls)
	}
	srv.onTimelineEvent(runID, timeline.Event{RunID: runID, Kind: timeline.EventGoalCandidate})
	waitForCandidatePlanner(t, planner, 2)
	select {
	case <-worker.release:
		t.Fatal("worker was released/canceled by the candidate wake")
	default:
	}
}

// Other events keep the old behavior: they are broadcast only and do not wake
// the planner.
func TestNonCandidateEventDoesNotWakePlanner(t *testing.T) {
	srv, _, _ := newTestServer(t, true)
	runID, planner, _, stop := startCandidateRun(t, srv)
	defer stop()
	srv.onTimelineEvent(runID, timeline.Event{RunID: runID, Kind: timeline.EventMessage})
	time.Sleep(150 * time.Millisecond)
	if calls := planner.count(); calls != 1 {
		t.Fatalf("non-candidate event woke the planner: calls=%d", calls)
	}
}
