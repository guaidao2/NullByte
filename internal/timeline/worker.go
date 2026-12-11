package timeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// EvidenceDraft is one raw observation produced by a worker. The service
// appends it as an immutable evidence event on the timeline.
type EvidenceDraft struct {
	Target  string `json:"target,omitempty"`
	Summary string `json:"summary,omitempty"`
	Body    string `json:"body,omitempty"`
	Hash    string `json:"hash,omitempty"`
}

// WorkerFinding is a finding proposed by a worker. EvidenceIndexes point into
// WorkerResult.Evidence and are resolved to timeline event IDs before write.
type WorkerFinding struct {
	Kind            string            `json:"kind"`
	Title           string            `json:"title"`
	Summary         string            `json:"summary,omitempty"`
	Detail          string            `json:"detail,omitempty"`
	FactKind        string            `json:"factKind,omitempty"`
	Data            map[string]string `json:"data,omitempty"`
	Target          string            `json:"target,omitempty"`
	Body            string            `json:"body,omitempty"`
	Status          string            `json:"status,omitempty"`
	EvidenceIndexes []int             `json:"evidenceIndexes,omitempty"`
}

// UnmarshalJSON tolerates scalar data values. The schema tells the model that
// data maps to strings, but models routinely emit numbers or booleans
// ("port": 8080). A strict map[string]string decode rejected the whole
// task_result, so the worker retried, then returned no evidence at all.
func (f *WorkerFinding) UnmarshalJSON(data []byte) error {
	type plain WorkerFinding
	aux := &struct {
		*plain
		Data map[string]any `json:"data"`
	}{plain: (*plain)(f)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if aux.Data != nil {
		f.Data = make(map[string]string, len(aux.Data))
		for key, value := range aux.Data {
			f.Data[key] = scalarString(value)
		}
	}
	return nil
}

func scalarString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		return strconv.FormatBool(typed)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	default:
		raw, err := json.Marshal(typed)
		if err != nil {
			return fmt.Sprint(typed)
		}
		return string(raw)
	}
}

// WorkerResult is the strict output of one generic worker run.
type WorkerResult struct {
	Evidence []EvidenceDraft `json:"evidence,omitempty"`
	Findings []WorkerFinding `json:"findings,omitempty"`
	Note     string          `json:"note,omitempty"`
	Done     bool            `json:"done,omitempty"`
}

// WorkerInput is the read-only state handed to a worker. It is also the body of
// the task file a child process reads, so the field names are a file contract.
type WorkerInput struct {
	Goal Goal `json:"goal"`
	// Scope is the run's starting origin, copied from run_started. It travels
	// with the task file so a child worker cannot lose the target address.
	Scope string `json:"scope,omitempty"`
	Brief string `json:"brief,omitempty"`
	// TeamView is the compact pre-claim war-room view (teammates and recent
	// broadcasts). Empty when team ops are disabled.
	TeamView string `json:"teamView,omitempty"`
	// Team is the side-channel contract for mid-assignment communication. Nil
	// when team ops are disabled.
	Team       *TeamChannel `json:"team,omitempty"`
	Assignment Assignment   `json:"assignment"`
	Events     []Event      `json:"events,omitempty"`
	Findings   []Finding    `json:"findings,omitempty"`
	// SoftBudgetRemaining is a hint for in-process workers. ProcessWorker
	// overwrites it immediately before writing the task file with the value
	// recomputed from SoftBudget/SoftBudgetStartedAt. 0 disables wrap-up.
	SoftBudgetRemaining time.Duration `json:"softBudgetRemaining,omitempty"`
	// SoftBudget and SoftBudgetStartedAt are in-process only: they let
	// ProcessWorker subtract task marshal/write and child spawn time. They are
	// never serialized, so the child still receives only a remaining duration.
	SoftBudget          time.Duration `json:"-"`
	SoftBudgetStartedAt time.Time     `json:"-"`
	// Observations is the bounded subtimeline tail (tool, args, result, exit)
	// the dispatcher collected before a tool-less conclusion. It is only set
	// for Conclude: an ordinary run sees its own tool results in-context.
	Observations []string `json:"observations,omitempty"`
}

// Worker runs one assignment. Implementations may be LLM/tool backed or fake
// for tests. Workers never write the timeline directly; the service does.
type Worker interface {
	Run(ctx context.Context, input WorkerInput) (WorkerResult, error)
}

// Concluder optionally summarizes a failed or timed-out assignment without
// tools. It may only produce note/asset/lead/negative, never new evidence or a
// solved result.
type Concluder interface {
	Conclude(ctx context.Context, input WorkerInput, failure string) (WorkerResult, error)
}

// WorkerService claims assignments and applies worker results to the timeline.
type WorkerService struct {
	Store     *Store
	Worker    Worker
	MaxEvents int
	// HeartbeatInterval overrides how often a running assignment's lease is
	// refreshed. Zero uses DefaultAssignmentLease/3.
	HeartbeatInterval time.Duration
	// ConcludeTimeout bounds the tool-less summary pass that follows a failed
	// assignment. Zero uses defaultConcludeTimeout.
	ConcludeTimeout time.Duration
	// Team enables the war-room layer. The zero value keeps the isolated
	// baseline: no side-channel files, no broadcasts, no message reads.
	Team TeamConfig
	// SoftBudget bounds one ordinary assignment's model/tool run. Zero means no
	// soft budget: only the configured hard child timeout or a cancellation
	// stops it.
	SoftBudget time.Duration
	// BootstrapBudget is the soft budget for the initial exploration pass.
	// Zero means no soft budget for bootstrap.
	BootstrapBudget time.Duration
	// OnSubEvent is notified after a tool observation is persisted. The server
	// uses it to push the subtimeline over SSE; it is never wired into the main
	// timeline or the planner prompt.
	OnSubEvent func(SubEvent)
	// OnEvent is notified after the service appends a decision-relevant event
	// of its own (currently goal_candidate), so the server can broadcast it.
	OnEvent func(Event)
	// Secrets are the operator's own credential values (provider api keys,
	// auth secret). They are the only strings the subtimeline redactor hides;
	// target loot such as JWTs and cookies stays visible.
	Secrets []string
	// StopRequested is the commander's pause-batch predicate. It is checked
	// before every claim so a pause that lands during a planner call stops the
	// next batch from claiming work.
	StopRequested func() bool
	// beforeClaim is a test seam for a slow non-claiming RunOnce. Production
	// leaves it nil.
	beforeClaim func() error
	// afterClaim is a test seam between ClaimAssignment and registerRunning.
	// Production leaves it nil.
	afterClaim    func(Assignment)
	runningMu     sync.Mutex
	runningCancel map[string]runningRegistration
	// pendingCancel remembers planner cancellations for assignments whose
	// worker context is not registered yet (the claim -> register window).
	pendingCancel map[string]time.Time
	runningToken  uint64
}

// runningRegistration ties one cancel func to the registration that created
// it, so a stale worker cannot unregister a newer worker for the same
// assignment (a lease can be reclaimed while the old run is still unwinding).
type runningRegistration struct {
	token  uint64
	cancel context.CancelFunc
}

// pendingCancelTTL bounds the tombstone table: a canceled pending assignment is
// never claimed, and a cancellation whose claim never happens must not leak.
const pendingCancelTTL = 10 * time.Minute

// RegisterRunning records how to cancel one running assignment. It is used by
// the planner control path to cancel a specific assignment without touching
// its siblings.
func (s *WorkerService) registerRunning(assignmentID string, cancel context.CancelFunc) uint64 {
	if s == nil || strings.TrimSpace(assignmentID) == "" || cancel == nil {
		return 0
	}
	s.runningMu.Lock()
	if s.runningCancel == nil {
		s.runningCancel = map[string]runningRegistration{}
	}
	if s.pendingCancel == nil {
		s.pendingCancel = map[string]time.Time{}
	}
	s.runningToken++
	token := s.runningToken
	s.runningCancel[assignmentID] = runningRegistration{token: token, cancel: cancel}
	_, canceledEarly := s.pendingCancel[assignmentID]
	delete(s.pendingCancel, assignmentID)
	s.prunePendingCancelsLocked(time.Now())
	s.runningMu.Unlock()
	if canceledEarly {
		// A planner cancel landed after the claim but before this registration.
		// The store row is already canceled; stop the worker before it runs.
		cancel()
	}
	return token
}

// unregisterRunning removes a registration only while it is still the current
// one. The token check is what keeps an old (reclaimed) worker's defer from
// deleting the live worker's cancel func.
func (s *WorkerService) unregisterRunning(assignmentID string, token uint64) {
	if s == nil || token == 0 {
		return
	}
	s.runningMu.Lock()
	if current, ok := s.runningCancel[assignmentID]; ok && current.token == token {
		delete(s.runningCancel, assignmentID)
	}
	s.runningMu.Unlock()
}

// prunePendingCancelsLocked drops expired tombstones; caller holds runningMu.
// It only prunes when the table has grown, so the common path stays cheap.
func (s *WorkerService) prunePendingCancelsLocked(at time.Time) {
	if len(s.pendingCancel) <= 64 {
		return
	}
	for id, ts := range s.pendingCancel {
		if at.Sub(ts) > pendingCancelTTL {
			delete(s.pendingCancel, id)
		}
	}
}

// CancelAssignment cancels the worker context of one running assignment. It
// does not touch other assignments. When the assignment is between claim and
// registration, the request is remembered as a tombstone and honored by
// registerRunning.
func (s *WorkerService) CancelAssignment(assignmentID string) {
	if s == nil {
		return
	}
	assignmentID = strings.TrimSpace(assignmentID)
	if assignmentID == "" {
		return
	}
	s.runningMu.Lock()
	if s.pendingCancel == nil {
		s.pendingCancel = map[string]time.Time{}
	}
	var cancel context.CancelFunc
	if entry, ok := s.runningCancel[assignmentID]; ok {
		cancel = entry.cancel
	} else {
		s.pendingCancel[assignmentID] = time.Now()
	}
	s.runningMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// batchState lets one worker's goal candidate stop the rest of the batch from
// claiming new assignments. It never cancels a running worker.
type batchState struct {
	mu      sync.Mutex
	stopped bool
	// stopGen increments on every Stop. The scheduler uses it to distinguish a
	// candidate this plan already read from a stop that landed while the plan
	// was running, so reopening claims cannot swallow the newer candidate.
	stopGen uint64
}

func (b *batchState) Stop() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.stopped = true
	b.stopGen++
	b.mu.Unlock()
}

func (b *batchState) Stopped() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopped
}

// StopGeneration returns the current stop generation. The scheduler snapshots
// it before a planner pass.
func (b *batchState) StopGeneration() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopGen
}

// ReopenIfGeneration clears the stop flag only when no new stop landed since gen
// was captured. Check and open happen under the same lock, so a candidate
// arriving between the scheduler's DB check and the reopen cannot be missed.
func (b *batchState) ReopenIfGeneration(gen uint64) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopGen != gen {
		return false
	}
	b.stopped = false
	return true
}

// Open re-enables claiming after the planner has handled a candidate without
// achieving the goal.
func (b *batchState) Open() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.stopped = false
	b.mu.Unlock()
}

type batchStateKey struct{}

func withBatchState(ctx context.Context, state *batchState) context.Context {
	if state == nil {
		return ctx
	}
	return context.WithValue(ctx, batchStateKey{}, state)
}

func batchStateFrom(ctx context.Context) *batchState {
	state, _ := ctx.Value(batchStateKey{}).(*batchState)
	return state
}

// signalGoalCandidate records the candidate once and stops the batch from
// claiming further assignments. The planner, not this method, decides whether
// the goal is achieved.
func (s *WorkerService) signalGoalCandidate(ctx context.Context, runID, workerID string, assignment Assignment, flag, findingID, source string) {
	summary := "goal candidate"
	if strings.TrimSpace(flag) != "" {
		summary = "goal candidate: " + sanitizeToolText(flag, 120)
	} else if strings.TrimSpace(source) != "" {
		summary = "goal candidate: " + sanitizeToolText(source, 120)
	}
	event, created, err := s.Store.AppendGoalCandidateIfNew(ctx, Event{
		RunID: runID, Actor: workerID, Kind: EventGoalCandidate,
		Target: assignment.Target, Summary: summary,
		Body: goalCandidateBody(assignment.ID, findingID, flag),
	})
	if err != nil || !created {
		return
	}
	batchStateFrom(ctx).Stop()
	if s.OnEvent != nil {
		s.OnEvent(event)
	}
}

// remainingSoftBudget subtracts parent-side preparation time from the
// configured budget. A non-positive result is represented as a tiny negative
// duration: zero means "wrap-up disabled", while negative means "already
// expired, switch to wrap-up immediately without canceling an in-flight call".
func remainingSoftBudget(budget time.Duration, startedAt time.Time) time.Duration {
	if budget <= 0 {
		return 0
	}
	remaining := budget - time.Since(startedAt)
	if remaining <= 0 {
		return -time.Nanosecond
	}
	return remaining
}

// softBudgetFor returns the effective soft budget for one phase.
func (s *WorkerService) softBudgetFor(phase string) time.Duration {
	if phase == AssignmentPhaseBootstrap {
		return s.BootstrapBudget
	}
	return s.SoftBudget
}

// concludeObservationDigest reads the assignment's retained subtimeline tail
// before a tool-less conclusion. A conclusion child has no transcript, so this
// digest is the only record of what the failed run actually observed. A read
// failure degrades to no observations: it must never block the conclusion.
func (s *WorkerService) concludeObservationDigest(ctx context.Context, runID, assignmentID string) []string {
	if s == nil || s.Store == nil || strings.TrimSpace(assignmentID) == "" {
		return nil
	}
	events, err := s.Store.SubEvents(ctx, runID, assignmentID, MaxConcludeObservations)
	if err != nil {
		return nil
	}
	return concludeObservationLines(events)
}

// defaultConcludeTimeout keeps a second full worker timeout from doubling the
// time a dead assignment blocks its queue slot.
const defaultConcludeTimeout = 5 * time.Minute

// concludeTimeout returns the effective conclusion deadline.
func (s *WorkerService) concludeTimeout() time.Duration {
	if s.ConcludeTimeout > 0 {
		return s.ConcludeTimeout
	}
	return defaultConcludeTimeout
}

// heartbeatInterval returns the effective lease-refresh cadence.
func (s *WorkerService) heartbeatInterval() time.Duration {
	if s.HeartbeatInterval > 0 {
		return s.HeartbeatInterval
	}
	return DefaultAssignmentLease / 3
}

// applyConcluded records a tool-less summary. It never writes evidence: a
// conclusion is memory, not proof.
func (s *WorkerService) applyConcluded(ctx context.Context, runID, workerID string, assignment Assignment, result WorkerResult, failure string) (bool, error) {
	existing := map[string]bool{}
	if findings, err := s.Store.Findings(ctx, runID, 0); err == nil {
		for _, finding := range findings {
			existing[findingKey(finding)] = true
		}
	}
	usable := false
	primaryID := ""
	primaryRank := -1
	for _, draft := range result.Findings {
		kind := strings.ToLower(strings.TrimSpace(draft.Kind))
		switch kind {
		case FindingAsset, FindingLead, FindingNegative, FindingCorrection:
		default:
			continue
		}
		if strings.TrimSpace(draft.Title) == "" {
			continue
		}
		usable = true
		// A conclusion has no evidence to confirm anything, so it can never
		// carry a status beyond open.
		key := findingKey(Finding{Kind: kind, Title: draft.Title, Target: draft.Target})
		if existing[key] {
			// A retried objective must not grow a duplicate lead every time.
			continue
		}
		// A conclusion is memory, not proof: mark its provenance so the
		// planner renders it as an unverified lead and CapturedFlags ignores
		// any flag-shaped string it may contain.
		conclusion := markFindingUnverifiedConclusion(Finding{Data: draft.Data})
		finding, err := s.Store.AddFinding(ctx, Finding{
			RunID: runID, Actor: workerID, Kind: kind, Title: draft.Title,
			Summary: draft.Summary, Detail: draft.Detail, FactKind: draft.FactKind,
			Data: conclusion.Data, Target: draft.Target, Body: draft.Body,
			Status: StatusOpen, SourceAssignmentID: assignment.ID,
		})
		if err != nil {
			return false, err
		}
		existing[key] = true
		if rank := findingRank(kind); rank > primaryRank {
			primaryRank = rank
			primaryID = finding.ID
		}
	}
	if !usable {
		// A conclusion with no usable finding is not a dead end: the failure
		// may be infrastructure (provider overload, iteration budget, invalid
		// final JSON), and writing "此路不通" here would retire a direction the
		// worker never actually explored. Keep the note and fail the attempt.
		if strings.TrimSpace(result.Note) != "" {
			if _, err := s.Store.Append(ctx, Event{
				RunID: runID, Actor: workerID, Kind: EventMessage,
				Target: assignment.Target, Summary: "worker concluded", Body: result.Note,
			}); err != nil {
				return false, err
			}
		}
		if err := s.Store.FailAssignment(ctx, assignment.ID, workerID, "conclusion produced no usable finding"); err != nil {
			if errors.Is(err, ErrConflict) {
				return false, nil
			}
			return false, err
		}
		return false, nil
	}
	if primaryID != "" {
		if err := s.Store.LinkAssignmentFact(ctx, assignment.ID, workerID, primaryID); err != nil {
			if errors.Is(err, ErrConflict) {
				return false, nil
			}
			return false, err
		}
	}
	if strings.TrimSpace(result.Note) != "" {
		if _, err := s.Store.Append(ctx, Event{
			RunID: runID, Actor: workerID, Kind: EventMessage,
			Target: assignment.Target, Summary: "worker concluded", Body: result.Note,
		}); err != nil {
			return false, err
		}
	}
	if err := s.Store.CompleteAssignment(ctx, assignment.ID, workerID, "completed"); err != nil {
		if errors.Is(err, ErrConflict) {
			return false, nil
		}
		return false, err
	}
	_, err := s.Store.Append(ctx, Event{
		RunID: runID, Actor: workerID, Kind: EventAssignmentConcluded,
		Target: assignment.Target, Summary: "assignment concluded", Body: clipText(failure, 2000),
	})
	return err == nil, err
}

// ensureDeadEndFinding is intentionally gone: a negative fact must come from a
// worker that explicitly reported one, never from the dispatcher guessing.

func findingRank(kind string) int {
	switch kind {
	case FindingResult:
		return 3
	case FindingAsset:
		return 2
	case FindingLead, FindingCorrection:
		return 1
	default:
		return 0
	}
}

// synthesizedTitle keeps a finding the model forgot to title. Empty titles used
// to hit a silent continue, so a whole run's observations were dropped.
func synthesizedTitle(draft WorkerFinding) string {
	candidates := []string{draft.Summary, draft.Detail}
	for _, key := range []string{"summary", "evidence", "title", "description"} {
		candidates = append(candidates, draft.Data[key])
	}
	for _, candidate := range candidates {
		if text := strings.TrimSpace(candidate); text != "" {
			return clipText(text, 80)
		}
	}
	return ""
}

// startHeartbeat refreshes the claim lease while the worker runs, so a slow
// assignment is never mistaken for a stale one and stolen. onLost is called
// once when the lease is lost (another worker reclaimed the assignment); the
// returned func stops the loop and waits for it to exit.
func (s *WorkerService) startHeartbeat(ctx context.Context, assignmentID, workerID string, onLost func()) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	interval := s.heartbeatInterval()
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		lost := false
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				err := s.Store.HeartbeatAssignment(ctx, assignmentID, workerID)
				if errors.Is(err, ErrConflict) {
					if !lost && onLost != nil {
						lost = true
						onLost()
					}
					return
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// RunBatch claims and runs up to workers assignments concurrently. Each
// concurrent slot uses a distinct worker id so claims/leases remain attributable.
// BatchFailureError reports a batch in which every claimed assignment failed.
// The scheduler records it and decides whether to continue; it is not itself a
// run-terminal error.
type BatchFailureError struct {
	Err error
}

func (e *BatchFailureError) Error() string {
	if e == nil || e.Err == nil {
		return "timeline: every assignment in the batch failed"
	}
	return "timeline: every assignment in the batch failed: " + e.Err.Error()
}

func (e *BatchFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Slots poll briefly when the queue is momentarily empty. The whole batch ends
// only after every slot has been idle with no running assignment for the grace
// period, so a planner that adds pending work while a sibling is still running
// does not leave dead slots behind.
const (
	batchSlotRetryInterval = 250 * time.Millisecond
	batchStopPollInterval  = 50 * time.Millisecond
	batchIdleGrace         = 1200 * time.Millisecond
	// A RunOnce that takes at least this long without claiming is treated as
	// real busy work: it restarts the idle window instead of being counted as
	// idle. Fast empty polls keep the existing window so the batch can end.
	batchSlowClaimThreshold = 100 * time.Millisecond
)

func (s *WorkerService) RunBatch(ctx context.Context, runID, workerID string, workers int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if workers <= 0 {
		workers = 1
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ran := 0
	succeeded := 0
	busy := 0
	slowBusy := false
	var idleSince time.Time
	var firstErr error
	state := &batchState{}
	batchCtx := withBatchState(ctx, state)
	stopRequested := func() bool {
		return s.StopRequested != nil && s.StopRequested()
	}
	for i := 0; i < workers; i++ {
		if state.Stopped() {
			break
		}
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			slotWorkerID := fmt.Sprintf("%s-%d", workerID, index+1)
			for {
				// Re-check stop/ctx before every claim. A stopped batch or a
				// pause must not claim another assignment after the current one.
				if batchCtx.Err() != nil || state.Stopped() {
					return
				}
				if stopRequested() {
					return
				}
				mu.Lock()
				busy++
				mu.Unlock()
				callStart := time.Now()
				did, err := s.RunOnce(batchCtx, runID, slotWorkerID)
				callDuration := time.Since(callStart)
				mu.Lock()
				busy--
				if did {
					// Any claim is activity: restart the whole-batch idle clock.
					idleSince = time.Time{}
					slowBusy = false
				} else {
					if callDuration >= batchSlowClaimThreshold {
						// Remember slow non-claim work even while another slot is
						// busy; it must restart the grace window once all busy
						// slots drain, or the old pre-busy idle time leaks in.
						slowBusy = true
					}
					if busy == 0 {
						if slowBusy {
							idleSince = time.Now()
							slowBusy = false
						} else if idleSince.IsZero() {
							// The last busy slot just became idle; start a fresh
							// window now that the whole batch is empty.
							idleSince = time.Now()
						}
					}
				}
				if did {
					ran++
				}
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
				} else if did {
					succeeded++
				}
				idle := !did && busy == 0
				if idle && idleSince.IsZero() {
					idleSince = time.Now()
				}
				idleExpired := idle && !idleSince.IsZero() && time.Since(idleSince) >= batchIdleGrace
				mu.Unlock()
				if did {
					if err != nil {
						// The assignment is already marked failed. Keep the slot
						// available for other claimable work.
						continue
					}
					continue
				}
				if idleExpired {
					return
				}
				// A sibling's candidate or a commander pause may already have
				// landed while this slot was empty; leave immediately.
				if state.Stopped() || stopRequested() {
					return
				}
				// Queue is momentarily empty. Stay alive for a new plan's pending
				// work instead of killing this slot for the rest of the batch.
				// Poll for stop/pause so it never waits the full retry interval.
				retry := time.NewTimer(batchSlotRetryInterval)
				stopPoll := time.NewTicker(batchStopPollInterval)
			wait:
				for {
					select {
					case <-batchCtx.Done():
						retry.Stop()
						stopPoll.Stop()
						return
					case <-stopPoll.C:
						if state.Stopped() || stopRequested() {
							retry.Stop()
							stopPoll.Stop()
							return
						}
					case <-retry.C:
						stopPoll.Stop()
						break wait
					}
				}
			}
		}(i)
	}
	wg.Wait()
	if firstErr != nil && succeeded == 0 {
		// All claimed assignments failed. Record it, but let the scheduler
		// continue to the next round/planner decision.
		if s.Store != nil {
			_, _ = s.Store.Append(ctx, Event{
				RunID: runID, Actor: "orchestrator", Kind: EventBatchFailed,
				Summary: "every assignment in the batch failed",
				Body:    firstErr.Error(),
			})
		}
		return ran, &BatchFailureError{Err: firstErr}
	}
	return ran, nil
}

// errEmptyWorkerResult marks a child that exited successfully but produced no
// evidence or finding. The assignment is failed, and the batch must see an
// error so all-empty batches count toward the failure limit.
var errEmptyWorkerResult = errors.New("timeline: worker returned no evidence or finding")

// RunOnce claims and executes at most one assignment. It returns true when an
// assignment was claimed (success or failure), false when the queue is empty.
func (s *WorkerService) RunOnce(ctx context.Context, runID, workerID string) (bool, error) {
	if s == nil || s.Store == nil {
		return false, fmt.Errorf("timeline: nil worker store")
	}
	if s.Worker == nil {
		return false, fmt.Errorf("timeline: nil worker")
	}
	workerID = strings.TrimSpace(workerID)
	goal, err := s.Store.Goal(ctx, runID)
	if err != nil {
		return false, err
	}
	if goal.Status == GoalAchieved {
		// The run is over: do not claim new work, even if the scheduler has not
		// observed the external achievement yet. ClaimAssignment repeats this
		// check inside its transaction to close the remaining race.
		return false, nil
	}
	if batchStateFrom(ctx).Stopped() {
		// A sibling already produced a goal candidate: do not claim anything
		// new, so the planner gets a stable picture before the next batch.
		return false, nil
	}
	if s.StopRequested != nil && s.StopRequested() {
		// The commander paused the batch while this slot was waiting for a
		// planner call. Do not claim new work.
		return false, nil
	}
	if s.beforeClaim != nil {
		if err := s.beforeClaim(); err != nil {
			return false, err
		}
	}
	assignment, ok, err := s.Store.ClaimAssignment(ctx, runID, workerID)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if s.afterClaim != nil {
		s.afterClaim(assignment)
	}
	// The soft budget covers claim-to-child-start. RunOnce records startedAt so
	// ProcessWorker can recompute the remaining duration immediately before the
	// task file is written.
	softStarted := time.Now()
	// Register the cancel handle as soon as the claim is ours, before any
	// further reads. A planner cancel that lands after the claim then finds a
	// live context instead of only changing the store row, and a tombstone left
	// by a cancel in the claim -> register window is consumed here.
	workerCtx, cancelWorker := context.WithCancel(ctx)
	registerToken := s.registerRunning(assignment.ID, cancelWorker)
	defer cancelWorker()
	defer s.unregisterRunning(assignment.ID, registerToken)
	// Bookkeeping after a claim must survive a client abort: otherwise the
	// assignment stays running forever and its target+objective can never be
	// reclaimed. Only the model/tool run uses the cancelable request context.
	bookCtx := context.WithoutCancel(ctx)
	// Re-read the assignment after registering. This closes the window where a
	// cancel changed the store row before the registry knew about the worker.
	if status, statusErr := s.Store.AssignmentStatus(bookCtx, runID, assignment.ID); statusErr == nil {
		if status == AssignmentCanceled || status == AssignmentFailed || status == AssignmentDone {
			return true, nil
		}
	} else if !errors.Is(statusErr, ErrNotFound) {
		_ = s.Store.FailAssignment(bookCtx, assignment.ID, workerID, "assignment status read failed")
		return true, statusErr
	}
	events, err := s.Store.List(bookCtx, runID, Filter{Limit: s.MaxEvents})
	if err != nil {
		_ = s.Store.FailAssignment(bookCtx, assignment.ID, workerID, "timeline read failed")
		return true, err
	}
	findings, err := s.Store.Findings(bookCtx, runID, 0)
	if err != nil {
		_ = s.Store.FailAssignment(bookCtx, assignment.ID, workerID, "findings read failed")
		return true, err
	}
	briefText := ""
	if brief, berr := s.Store.Brief(bookCtx, runID); berr == nil {
		briefText = brief.PlanText()
	} else if errors.Is(berr, ErrNotFound) {
		if built, buildErr := BuildBrief(bookCtx, s.Store, runID, ""); buildErr == nil {
			briefText = built.PlanText()
			_, _ = s.Store.SaveBrief(bookCtx, built)
		}
	}
	// The worker run is canceled as soon as the heartbeat notices the claim was
	// lost, so a stolen assignment cannot keep writing facts in parallel.
	// workerCtx/cancelWorker were created and registered immediately after the
	// claim (see above), so no claim -> register window remains here.
	workerCtx = WithToolEventSink(workerCtx, func(event ToolEvent) {
		event.RunID = runID
		event.AssignmentID = assignment.ID
		persisted, written, err := persistToolObservation(bookCtx, s.Store, runID, assignment.ID, event, s.Secrets)
		if err != nil || !written {
			return
		}
		if s.OnSubEvent != nil {
			s.OnSubEvent(persisted)
		}
	})
	stopHeartbeat := s.startHeartbeat(bookCtx, assignment.ID, workerID, cancelWorker)
	defer stopHeartbeat()
	scope := originScope(bookCtx, s.Store, runID)
	teamView := ""
	if s.Team.Enabled {
		if room, roomErr := BuildWarRoom(bookCtx, s.Store, runID, s.Team); roomErr == nil {
			teamView = room.WorkerText()
		}
	}
	session, sessionErr := startTeamSession(workerCtx, s.Store, s.Team, runID, workerID, assignment.ID)
	if sessionErr != nil {
		// Team-ops plumbing is coordination, not evidence: a failure here must
		// degrade to the isolated baseline, never fail the assignment.
		session = nil
	}
	succeeded := false
	if session != nil {
		defer func() { session.Close(succeeded) }()
	}
	// A soft budget is a wrap-up deadline, not a context cancel: the same
	// worker/session stops exploring and submits with task_result, so no
	// context or transcript is lost.
	runCtx := workerCtx
	budget := s.softBudgetFor(assignment.Phase)
	input := WorkerInput{
		Goal: goal, Scope: scope, Brief: briefText, TeamView: teamView,
		Assignment: assignment, Events: events, Findings: findings,
		SoftBudgetRemaining: remainingSoftBudget(budget, softStarted),
		SoftBudget:          budget,
		SoftBudgetStartedAt: softStarted,
	}
	if session != nil {
		input.Team = session.Input()
	}
	result, err := s.Worker.Run(runCtx, input)
	if workerCtx.Err() != nil {
		// The batch/run was canceled while the worker was in flight. Its late
		// result must not write evidence/findings or complete the assignment.
		failErr := s.Store.FailAssignment(bookCtx, assignment.ID, workerID,
			"assignment canceled before its result was applied")
		if failErr != nil {
			if errors.Is(failErr, ErrConflict) {
				// A planner cancel already moved the assignment out of running;
				// its late result is intentionally discarded and must not count
				// as a failed claim.
				return true, nil
			}
			return true, failErr
		}
		return true, workerCtx.Err()
	}
	if err != nil {
		if concluder, ok := s.Worker.(Concluder); ok && workerCtx.Err() == nil {
			// The conclusion is a new turn bounded by ConcludeTimeout, but it
			// still derives from the worker context: a pause, goal, run cancel or
			// planner cancel must stop it immediately instead of holding the pool
			// open for the full timeout.
			concludeCtx, cancel := context.WithTimeout(workerCtx, s.concludeTimeout())
			conclusion, concludeErr := concluder.Conclude(concludeCtx, WorkerInput{
				Goal: goal, Scope: scope, Brief: briefText, TeamView: teamView,
				Assignment: assignment, Events: events, Findings: findings,
				Observations: s.concludeObservationDigest(bookCtx, runID, assignment.ID),
			}, err.Error())
			cancel()
			if cancelErr := workerCtx.Err(); cancelErr != nil {
				_ = s.Store.FailAssignment(bookCtx, assignment.ID, workerID,
					"assignment canceled during conclusion")
				return true, cancelErr
			}
			if concludeErr == nil && workerResultMeaningful(conclusion) {
				if _, applyErr := s.applyConcluded(bookCtx, runID, workerID, assignment, conclusion, err.Error()); applyErr == nil {
					return true, nil
				}
			}
		}
		_ = s.Store.FailAssignment(bookCtx, assignment.ID, workerID, err.Error())
		if errors.Is(err, ErrWorkerProcess) {
			// Without a Concluder there is no summary to apply. The assignment
			// is already marked failed; returning the infrastructure error here
			// would turn every crashed child into a batch failure and end the run.
			return true, nil
		}
		return true, err
	}
	if len(result.Evidence) == 0 && len(result.Findings) == 0 {
		// A successful child that returns neither evidence nor a finding has
		// not learned anything about the target. Do not mint a negative fact:
		// that would mark an untried direction as a dead end. Give the
		// conclusion fallback one chance to salvage the assignment from its
		// retained observations before failing it.
		if concluder, ok := s.Worker.(Concluder); ok && workerCtx.Err() == nil {
			concludeCtx, cancel := context.WithTimeout(workerCtx, s.concludeTimeout())
			conclusion, concludeErr := concluder.Conclude(concludeCtx, WorkerInput{
				Goal: goal, Scope: scope, Brief: briefText, TeamView: teamView,
				Assignment: assignment, Events: events, Findings: findings,
				Observations: s.concludeObservationDigest(bookCtx, runID, assignment.ID),
			}, "worker returned no evidence or finding")
			cancel()
			if cancelErr := workerCtx.Err(); cancelErr != nil {
				_ = s.Store.FailAssignment(bookCtx, assignment.ID, workerID,
					"assignment canceled during conclusion")
				return true, cancelErr
			}
			if concludeErr == nil && workerResultMeaningful(conclusion) {
				usable, applyErr := s.applyConcluded(bookCtx, runID, workerID, assignment, conclusion, "worker returned no evidence or finding")
				if applyErr == nil {
					if usable {
						return true, nil
					}
					// applyConcluded already failed the assignment with no usable
					// finding. Do not call FailAssignment again (that would look
					// like a conflict); report the empty-result failure instead.
					if strings.TrimSpace(result.Note) != "" {
						_, _ = s.Store.Append(bookCtx, Event{
							RunID: runID, Actor: workerID, Kind: EventMessage,
							Target: assignment.Target, Summary: "worker", Body: result.Note,
						})
					}
					return true, errEmptyWorkerResult
				}
			}
		}
		if strings.TrimSpace(result.Note) != "" {
			_, _ = s.Store.Append(bookCtx, Event{
				RunID: runID, Actor: workerID, Kind: EventMessage,
				Target: assignment.Target, Summary: "worker", Body: result.Note,
			})
		}
		failErr := s.Store.FailAssignment(bookCtx, assignment.ID, workerID, "worker returned no evidence or finding")
		if failErr != nil {
			if errors.Is(failErr, ErrConflict) {
				return true, nil
			}
			return true, failErr
		}
		return true, errEmptyWorkerResult
	}
	candidateFlag := ""
	candidateFinding := ""
	candidateSource := ""
	evidenceIDs := make([]string, 0, len(result.Evidence))
	for _, draft := range result.Evidence {
		event, err := s.Store.Append(bookCtx, Event{
			RunID: runID, Actor: workerID, Kind: EventEvidence, AssignmentID: assignment.ID,
			Target: draft.Target, Summary: draft.Summary, Body: draft.Body,
		})
		if err != nil {
			_ = s.Store.FailAssignment(bookCtx, assignment.ID, workerID, "evidence write failed")
			return true, err
		}
		evidenceIDs = append(evidenceIDs, event.ID)
		if flag := jobCandidateText(draft.Body, draft.Summary); flag != "" && candidateFlag == "" {
			candidateFlag = flag
			candidateSource = "evidence"
		}
	}
	wroteFinding := false
	primaryID := ""
	primaryRank := -1
	for _, draft := range result.Findings {
		if strings.TrimSpace(draft.Title) == "" {
			draft.Title = synthesizedTitle(draft)
		}
		if strings.TrimSpace(draft.Title) == "" {
			continue
		}
		ids := make([]string, 0, len(draft.EvidenceIndexes))
		for _, index := range draft.EvidenceIndexes {
			if index >= 0 && index < len(evidenceIDs) {
				ids = append(ids, evidenceIDs[index])
			}
		}
		kind := strings.ToLower(strings.TrimSpace(draft.Kind))
		if kind == "" {
			kind = FindingResult
		}
		if kind == FindingHint {
			// Hints are human guidance; a worker may not mint them.
			continue
		}
		status := draft.Status
		if status == "" {
			status = StatusOpen
		}
		finding := Finding{
			RunID: runID, Actor: workerID, Kind: kind, Title: draft.Title,
			Summary: draft.Summary, Detail: draft.Detail, FactKind: draft.FactKind,
			Data: draft.Data, Target: draft.Target, Body: draft.Body,
			EvidenceIDs: ids, Status: status, SourceAssignmentID: assignment.ID,
		}
		created, err := s.Store.AddFinding(bookCtx, finding)
		if err != nil {
			_ = s.Store.FailAssignment(bookCtx, assignment.ID, workerID, "finding write failed")
			return true, err
		}
		wroteFinding = true
		if flag := jobCandidateText(draft.Title, draft.Summary, draft.Detail, draft.Body); flag != "" {
			if candidateFlag == "" {
				candidateFlag = flag
			}
			candidateFinding = created.ID
			candidateSource = "finding"
		}
		// A result finding is itself a goal candidate even without a
		// flag-shaped string: it is the worker claiming the assignment outcome
		// is worth the planner's attention.
		if kind == FindingResult && candidateFinding == "" {
			candidateFinding = created.ID
			if candidateSource == "" {
				candidateSource = "result finding"
			}
		}
		if rank := findingRank(kind); rank > primaryRank {
			primaryRank = rank
			primaryID = created.ID
		}
	}
	if strings.TrimSpace(result.Note) != "" {
		_, _ = s.Store.Append(bookCtx, Event{
			RunID: runID, Actor: workerID, Kind: EventMessage,
			Target: assignment.Target, Summary: "worker", Body: result.Note,
		})
		if flag := jobCandidateText(result.Note); flag != "" && candidateFlag == "" {
			candidateFlag = flag
			candidateSource = "note"
		}
	}
	if !wroteFinding && len(evidenceIDs) > 0 {
		summary := "observed during: " + assignment.Objective
		detail := ""
		if len(result.Evidence) > 0 {
			if strings.TrimSpace(result.Evidence[0].Summary) != "" {
				summary = result.Evidence[0].Summary
			}
			detail = result.Evidence[0].Body
		}
		created, err := s.Store.AddFinding(bookCtx, Finding{
			RunID: runID, Actor: workerID, Kind: FindingLead, FactKind: "observation",
			Title: "观察: " + clipText(assignment.Objective, 80), Summary: summary,
			Detail: detail, Target: assignment.Target, Body: detail,
			EvidenceIDs: evidenceIDs[:1], Status: StatusOpen, SourceAssignmentID: assignment.ID,
		})
		if err != nil {
			_ = s.Store.FailAssignment(bookCtx, assignment.ID, workerID, "observation write failed")
			return true, err
		}
		wroteFinding = true
		primaryRank = findingRank(FindingLead)
		primaryID = created.ID
	}
	// The worker submitted a result, but every finding in it was unusable
	// (blank title or a model-authored hint) and it wrote no evidence. That
	// is not an observation about the target, so it must not become a
	// negative fact: fail the assignment and let the planner try again.
	if !wroteFinding && len(evidenceIDs) == 0 {
		failErr := s.Store.FailAssignment(bookCtx, assignment.ID, workerID,
			fmt.Sprintf("worker produced no usable finding or evidence (dropped %d finding(s))", len(result.Findings)))
		if failErr != nil {
			if errors.Is(failErr, ErrConflict) {
				return true, nil
			}
			return true, failErr
		}
		return true, nil
	}
	if primaryID != "" {
		if err := s.Store.LinkAssignmentFact(bookCtx, assignment.ID, workerID, primaryID); err != nil {
			if errors.Is(err, ErrConflict) {
				return true, nil
			}
			return true, err
		}
	}
	if err := s.Store.CompleteAssignment(bookCtx, assignment.ID, workerID, "completed"); err != nil {
		if errors.Is(err, ErrConflict) {
			// A cancel/reclaim won the race. This is a clean cancellation.
			return true, nil
		}
		return true, err
	}
	succeeded = true
	if assignment.Phase == AssignmentPhaseBootstrap {
		_, _ = s.Store.Append(bookCtx, Event{
			RunID: runID, Actor: workerID, Kind: EventBootstrapDone,
			Target: assignment.Target, Summary: "bootstrap completed", Body: result.Note,
		})
	}
	if candidateFlag != "" || candidateFinding != "" || candidateSource != "" {
		// The planner decides. This only stops the batch from claiming new
		// assignments and wakes the planner with a goal_candidate event.
		s.signalGoalCandidate(bookCtx, runID, workerID, assignment, candidateFlag, candidateFinding, candidateSource)
	}
	return true, nil
}
