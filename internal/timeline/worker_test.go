package timeline

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeWorker struct {
	mu     sync.Mutex
	result WorkerResult
	err    error
	input  WorkerInput
	calls  int
	ids    []string
}

func (f *fakeWorker) Run(_ context.Context, input WorkerInput) (WorkerResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.input = input
	f.ids = append(f.ids, input.Assignment.Worker)
	return f.result, f.err
}

func TestWorkerServiceClaimsAndWrites(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "test upload"})
	if err != nil {
		t.Fatal(err)
	}
	worker := &fakeWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "http://chal/upload", Summary: "200 OK", Body: "upload accepted", Hash: "sha-1"}},
		Findings: []WorkerFinding{{
			Kind: FindingLead, Title: "upload accepted", Target: "http://chal/upload",
			Body: "check extension bypass", EvidenceIndexes: []int{0},
		}},
		Note: "upload path works",
	}}
	service := &WorkerService{Store: tl, Worker: worker}
	claimed, err := service.RunOnce(ctx, runID, "worker-a")
	if err != nil || !claimed {
		t.Fatalf("run once = %v, %v", claimed, err)
	}
	if worker.calls != 1 || worker.input.Assignment.ID != assignment.ID {
		t.Fatalf("worker input = %+v", worker.input)
	}
	done, _ := tl.Assignments(ctx, runID, AssignmentDone)
	if len(done) != 1 {
		t.Fatalf("done assignments = %+v", done)
	}
	evidence, err := tl.List(ctx, runID, Filter{Kinds: []string{EventEvidence}})
	if err != nil || len(evidence) != 1 {
		t.Fatalf("evidence = %+v, %v", evidence, err)
	}
	// The system computes the event hash; a model-supplied "hash" field is not
	// trusted and never becomes the timeline digest.
	if evidence[0].Hash == "sha-1" || len(evidence[0].Hash) != 64 {
		t.Fatalf("evidence hash = %q, want a system sha256", evidence[0].Hash)
	}
	if evidence[0].PrevHash != "" && len(evidence[0].PrevHash) != 64 {
		t.Fatalf("evidence prevHash = %q, want empty or a sha256", evidence[0].PrevHash)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 1 || len(findings[0].EvidenceIDs) != 1 {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	if findings[0].EvidenceIDs[0] != evidence[0].ID {
		t.Fatalf("finding evidence = %v, event = %s", findings[0].EvidenceIDs, evidence[0].ID)
	}
}

func TestWorkerServiceEmptyQueue(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	service := &WorkerService{Store: tl, Worker: &fakeWorker{}}
	claimed, err := service.RunOnce(ctx, runID, "worker-a")
	if err != nil || claimed {
		t.Fatalf("empty queue = %v, %v", claimed, err)
	}
}

func TestWorkerServiceFailureMarksAssignmentFailed(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "bad probe"}); err != nil {
		t.Fatal(err)
	}
	service := &WorkerService{Store: tl, Worker: &fakeWorker{err: errors.New("tool crashed")}}
	claimed, err := service.RunOnce(ctx, runID, "worker-a")
	if !claimed || err == nil {
		t.Fatalf("failure = %v, %v", claimed, err)
	}
	failed, _ := tl.Assignments(ctx, runID, AssignmentFailed)
	if len(failed) != 1 {
		t.Fatalf("failed assignments = %+v", failed)
	}
	events, _ := tl.List(ctx, runID, Filter{Kinds: []string{EventAssignmentFailed}})
	if len(events) != 1 {
		t.Fatalf("failed events = %+v", events)
	}
}

func TestWorkerDefaultsEmptyFindingKind(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &fakeWorker{result: WorkerResult{
		Findings: []WorkerFinding{{Title: "found something", Body: "raw"}},
	}}
	service := &WorkerService{Store: tl, Worker: worker}
	if claimed, err := service.RunOnce(ctx, runID, "worker-a"); err != nil || !claimed {
		t.Fatalf("run once = %v, %v", claimed, err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	if findings[0].Kind != FindingResult {
		t.Fatalf("empty kind should default to %q, got %q", FindingResult, findings[0].Kind)
	}
}

func TestWorkerServiceRunBatch(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "batch", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "batch", Objective: fmt.Sprintf("step-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	worker := &fakeWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "batch", Summary: "observed", Body: "raw"}},
	}}
	service := &WorkerService{Store: tl, Worker: worker}
	ran, err := service.RunBatch(ctx, runID, "batch-worker", 3)
	if err != nil {
		t.Fatal(err)
	}
	if ran != 3 {
		t.Fatalf("ran = %d, want 3", ran)
	}
	seen := map[string]bool{}
	for _, id := range worker.ids {
		seen[id] = true
	}
	if len(seen) != 3 {
		t.Fatalf("worker ids = %v, want 3 distinct", worker.ids)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(done) != 3 {
		t.Fatalf("done = %+v, %v", done, err)
	}
}

func TestWorkerReceivesOriginScope(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "human", Kind: EventRunStarted,
		Target: "http://target", Summary: "起点", Body: "http://target",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "inventory"}); err != nil {
		t.Fatal(err)
	}
	worker := &fakeWorker{result: WorkerResult{
		Evidence: []EvidenceDraft{{Target: "workspace", Summary: "observed", Body: "raw"}},
	}}
	service := &WorkerService{Store: tl, Worker: worker}
	claimed, err := service.RunOnce(ctx, runID, "worker-scope")
	if err != nil || !claimed {
		t.Fatalf("run once = %v, %v", claimed, err)
	}
	if worker.input.Scope != "http://target" {
		t.Fatalf("worker scope = %q", worker.input.Scope)
	}
}

func TestWorkerServiceRunBatchAllFailed(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "batch", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "batch", Objective: fmt.Sprintf("fail-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	worker := &fakeWorker{err: errors.New("boom")}
	service := &WorkerService{Store: tl, Worker: worker}
	ran, err := service.RunBatch(ctx, runID, "batch-worker", 2)
	if err == nil {
		t.Fatal("expected all-failed batch to return an error")
	}
	if ran != 2 {
		t.Fatalf("ran = %d, want 2 claimed", ran)
	}
	failed, ferr := tl.Assignments(ctx, runID, AssignmentFailed)
	if ferr != nil || len(failed) != 2 {
		t.Fatalf("failed = %+v, %v", failed, ferr)
	}
}

type fakeConcludingWorker struct {
	conclusion WorkerResult
	calls      int
}

func (f *fakeConcludingWorker) Run(context.Context, WorkerInput) (WorkerResult, error) {
	return WorkerResult{}, errors.New("worker timed out")
}

func (f *fakeConcludingWorker) Conclude(context.Context, WorkerInput, string) (WorkerResult, error) {
	f.calls++
	return f.conclusion, nil
}

func TestBootstrapFailureIsNotConcluded(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "inventory the scope", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "workspace", Objective: "inventory", Phase: AssignmentPhaseBootstrap,
	}); err != nil {
		t.Fatal(err)
	}
	worker := &bootstrapConcludingWorker{}
	service := &WorkerService{Store: tl, Worker: worker}
	ran, err := service.RunOnce(ctx, runID, "bootstrap-worker")
	if err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	if worker.concludeCalls != 0 {
		t.Fatalf("bootstrap failure must not run conclude: %d", worker.concludeCalls)
	}
	failed, err := tl.Assignments(ctx, runID, AssignmentFailed)
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed = %+v, %v", failed, err)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventBootstrapFailed}})
	if err != nil || len(events) != 1 {
		t.Fatalf("bootstrap_failed events = %+v, %v", events, err)
	}
	concluded, err := tl.List(ctx, runID, Filter{Kinds: []string{EventAssignmentConcluded}})
	if err != nil || len(concluded) != 0 {
		t.Fatalf("bootstrap failure must not conclude: %+v, %v", concluded, err)
	}
}

type bootstrapConcludingWorker struct {
	concludeCalls int
}

func (w *bootstrapConcludingWorker) Run(context.Context, WorkerInput) (WorkerResult, error) {
	return WorkerResult{}, errors.New("bootstrap timed out")
}

func (w *bootstrapConcludingWorker) Conclude(context.Context, WorkerInput, string) (WorkerResult, error) {
	w.concludeCalls++
	return WorkerResult{Note: "should not run"}, nil
}

func TestWorkerCancellationIsNotConcluded(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "finish", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "try once"}); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	worker := &cancelingWorker{cancel: cancel}
	service := &WorkerService{Store: tl, Worker: worker}
	ran, err := service.RunOnce(runCtx, runID, "cancel-worker")
	if !ran || err == nil {
		t.Fatalf("canceled worker = %v, %v; want a claimed assignment and an error", ran, err)
	}
	if worker.concludeCalls != 0 {
		t.Fatalf("cancellation must not conclude: %d", worker.concludeCalls)
	}
	failed, err := tl.Assignments(context.Background(), runID, AssignmentFailed)
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed = %+v, %v", failed, err)
	}
}

type cancelingWorker struct {
	cancel        context.CancelFunc
	concludeCalls int
}

func (w *cancelingWorker) Run(ctx context.Context, _ WorkerInput) (WorkerResult, error) {
	w.cancel()
	return WorkerResult{}, ctx.Err()
}

func (w *cancelingWorker) Conclude(context.Context, WorkerInput, string) (WorkerResult, error) {
	w.concludeCalls++
	return WorkerResult{Note: "should not run"}, nil
}

func TestConcludeDedupesExistingFindings(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "finish", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "earlier-worker", Kind: FindingLead,
		Title: "next lead", Target: "workspace", Status: StatusOpen,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "try once"}); err != nil {
		t.Fatal(err)
	}
	worker := &fakeConcludingWorker{conclusion: WorkerResult{Findings: []WorkerFinding{
		{Kind: FindingLead, Title: "next lead", Target: "workspace"},
		{Kind: FindingLead, Title: "fresh lead", Target: "workspace"},
		{Kind: FindingLead, Title: "fresh lead", Target: "workspace"},
	}}}
	service := &WorkerService{Store: tl, Worker: worker}
	if _, err := service.RunOnce(ctx, runID, "conclude-worker"); err != nil {
		t.Fatal(err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 2 {
		t.Fatalf("findings = %d (%+v), want the existing lead plus one fresh lead", len(findings), findings)
	}
}

func TestWorkerEmptyResultFailsAssignment(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "probe the login form"}); err != nil {
		t.Fatal(err)
	}
	service := &WorkerService{Store: tl, Worker: &fakeWorker{result: WorkerResult{}}}
	if ran, err := service.RunOnce(ctx, runID, "worker-a"); err == nil || !ran {
		t.Fatalf("run once = %v, %v; an empty result must be reported as a failure", ran, err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 0 {
		t.Fatalf("findings = %+v, %v; an empty result must not mint a dead end", findings, err)
	}
	failed, err := tl.Assignments(ctx, runID, AssignmentFailed)
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed = %+v, %v", failed, err)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventAssignmentFailed}})
	if err != nil || len(events) != 1 {
		t.Fatalf("assignment_failed events = %+v, %v", events, err)
	}
}

func TestWorkerProcessFailureIsNotConcluded(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "probe login"}); err != nil {
		t.Fatal(err)
	}
	worker := &processFailureWorker{}
	service := &WorkerService{Store: tl, Worker: worker}
	if ran, err := service.RunOnce(ctx, runID, "worker-a"); err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	if worker.concludeCalls != 0 {
		t.Fatalf("a crashed child must not be concluded: %d", worker.concludeCalls)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 0 {
		t.Fatalf("findings = %+v, %v; a crash must not mint a dead end", findings, err)
	}
	failed, err := tl.Assignments(ctx, runID, AssignmentFailed)
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed = %+v, %v", failed, err)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventAssignmentFailed}})
	if err != nil || len(events) != 1 {
		t.Fatalf("assignment_failed events = %+v, %v", events, err)
	}
}

type processFailureWorker struct{ concludeCalls int }

func (w *processFailureWorker) Run(context.Context, WorkerInput) (WorkerResult, error) {
	return WorkerResult{}, fmt.Errorf("%w: child crash", ErrWorkerProcess)
}

func (w *processFailureWorker) Conclude(context.Context, WorkerInput, string) (WorkerResult, error) {
	w.concludeCalls++
	return WorkerResult{Note: "should not be called"}, nil
}

func TestConcludeNoteOnlyDoesNotMintDeadEnd(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "finish", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "try once"}); err != nil {
		t.Fatal(err)
	}
	worker := &fakeConcludingWorker{conclusion: WorkerResult{Note: "nothing learned"}}
	service := &WorkerService{Store: tl, Worker: worker}
	if ran, err := service.RunOnce(ctx, runID, "conclude-worker"); err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	// A failure that produced no usable finding may be infrastructure (provider
	// overload, iteration budget). Recording it as "此路不通" would retire a
	// direction the worker never explored; the note is kept as a message and
	// the assignment is failed instead.
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 0 {
		t.Fatalf("findings = %+v, %v; a note-only conclusion must not mint a dead end", findings, err)
	}
	failed, err := tl.Assignments(ctx, runID, AssignmentFailed)
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed = %+v, %v", failed, err)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventMessage}})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Body == "nothing learned" {
			found = true
		}
	}
	if !found {
		t.Fatalf("conclusion note was dropped: %+v", events)
	}
}

func TestWorkerIgnoresModelHint(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &fakeWorker{result: WorkerResult{Findings: []WorkerFinding{{
		Kind: FindingHint, Title: "model-authored hint", Target: "workspace",
	}}}}
	service := &WorkerService{Store: tl, Worker: worker}
	if _, err := service.RunOnce(ctx, runID, "worker-a"); err != nil {
		t.Fatal(err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		if finding.Kind == FindingHint {
			t.Fatalf("model-authored hint was stored: %+v", finding)
		}
	}
}

func TestWorkerServiceConcludesFailureWithoutEvidence(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "finish", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "try once"}); err != nil {
		t.Fatal(err)
	}
	worker := &fakeConcludingWorker{conclusion: WorkerResult{
		Findings: []WorkerFinding{{
			Kind: FindingLead, Title: "next lead", Target: "workspace", Body: "try parameter X",
			Status: StatusConfirmed,
		}},
		Note: "summary after timeout",
	}}
	service := &WorkerService{Store: tl, Worker: worker}
	ran, err := service.RunOnce(ctx, runID, "conclude-worker")
	if err != nil {
		t.Fatal(err)
	}
	if !ran || worker.calls != 1 {
		t.Fatalf("ran=%v conclude calls=%d", ran, worker.calls)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(done) != 1 {
		t.Fatalf("done = %+v, %v", done, err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 1 || findings[0].Kind != FindingLead {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	if findings[0].Status != StatusOpen {
		t.Fatalf("concluded finding status = %q, want open", findings[0].Status)
	}
	evidence, err := tl.List(ctx, runID, Filter{Kinds: []string{EventEvidence}})
	if err != nil || len(evidence) != 0 {
		t.Fatalf("conclude must not add evidence: %+v, %v", evidence, err)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventAssignmentConcluded}})
	if err != nil || len(events) != 1 {
		t.Fatalf("concluded events = %+v, %v", events, err)
	}
}

func TestSynthesizedTitleKeepsFinding(t *testing.T) {
	draft := WorkerFinding{Kind: FindingResult, Data: map[string]string{
		"summary":  "path traversal bypasses the export filter",
		"evidence": "GET /api/v1/export/download?file=....//....//config/app.yaml -> 200",
	}}
	if got := synthesizedTitle(draft); got == "" {
		t.Fatal("expected a synthesized title")
	}
	plain := WorkerFinding{Summary: "root page is Yunshu 2.3.1", Title: ""}
	if got := synthesizedTitle(plain); got != "root page is Yunshu 2.3.1" {
		t.Fatalf("title = %q", got)
	}
	if got := synthesizedTitle(WorkerFinding{}); got != "" {
		t.Fatalf("empty draft must stay empty, got %q", got)
	}
}

// A fast slot keeps claiming after finishing its assignment instead of idling
// behind a slow sibling.
type slowShortWorker struct {
	mu    sync.Mutex
	calls int
}

func (w *slowShortWorker) Run(_ context.Context, input WorkerInput) (WorkerResult, error) {
	w.mu.Lock()
	w.calls++
	w.mu.Unlock()
	if input.Assignment.Objective == "long" {
		time.Sleep(250 * time.Millisecond)
	}
	return WorkerResult{Evidence: []EvidenceDraft{{
		Target: input.Assignment.Target, Summary: "observed", Body: "raw",
	}}}, nil
}

func TestWorkerServiceRunBatchFillsFinishedSlots(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "batch", ""); err != nil {
		t.Fatal(err)
	}
	for i, objective := range []string{"long", "short-1", "short-2", "short-3"} {
		if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "batch", Objective: objective}); err != nil {
			t.Fatal(err)
		}
		_ = i
	}
	worker := &slowShortWorker{}
	service := &WorkerService{Store: tl, Worker: worker}
	ran, err := service.RunBatch(ctx, runID, "batch-worker", 2)
	if err != nil {
		t.Fatal(err)
	}
	if ran != 4 {
		t.Fatalf("ran = %d, want 4 (fast slot must keep claiming)", ran)
	}
	done, err := tl.Assignments(ctx, runID, AssignmentDone)
	if err != nil || len(done) != 4 {
		t.Fatalf("done = %+v, %v", done, err)
	}
}

func TestWorkerServiceRunBatchStopsAfterGoalCandidate(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "batch", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "batch", Objective: fmt.Sprintf("step-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	service := &WorkerService{Store: tl, Worker: &candidateWorker{}}
	ran, err := service.RunBatch(ctx, runID, "batch-worker", 1)
	if err != nil {
		t.Fatal(err)
	}
	if ran != 1 {
		t.Fatalf("ran = %d after goal candidate, want 1", ran)
	}
	open, err := tl.Assignments(ctx, runID, AssignmentPending)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 2 {
		t.Fatalf("remaining pending = %d, want 2 (candidate stops new claims)", len(open))
	}
}

type pauseAfterFirstWorker struct {
	mu     sync.Mutex
	paused bool
}

func (w *pauseAfterFirstWorker) Run(_ context.Context, _ WorkerInput) (WorkerResult, error) {
	w.mu.Lock()
	w.paused = true
	w.mu.Unlock()
	return WorkerResult{Evidence: []EvidenceDraft{{Target: "batch", Summary: "ok", Body: "raw"}}}, nil
}

func (w *pauseAfterFirstWorker) stopped() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.paused
}

func TestWorkerServiceRunBatchStopsClaimingWhenPaused(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "batch", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "batch", Objective: fmt.Sprintf("step-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	worker := &pauseAfterFirstWorker{}
	service := &WorkerService{Store: tl, Worker: worker, StopRequested: worker.stopped}
	ran, err := service.RunBatch(ctx, runID, "batch-worker", 1)
	if err != nil {
		t.Fatal(err)
	}
	if ran != 1 {
		t.Fatalf("ran = %d after pause, want 1", ran)
	}
}
