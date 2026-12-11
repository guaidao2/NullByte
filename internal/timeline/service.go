package timeline

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/guaidao2/nullbyte/internal/store"
)

// batchOutcome is the result of one worker batch, delivered off the scheduler
// goroutine so a hint wake can run the planner without waiting for the batch.
type batchOutcome struct {
	ran int
	err error
}

// batchCancelGrace bounds how long Run waits for the in-flight batch after the
// run context is canceled. RunBatch is context-aware, so this is an emergency
// bound, not the normal path.
const batchCancelGrace = 10 * time.Second

// goalPollInterval is how often a running batch checks for an external goal
// achievement (planner wake covers planner-driven completion). The batch is
// canceled as soon as the goal closes.
const goalPollInterval = time.Second

// Service wires the append-only timeline, orchestrator and worker pool into
// one small run loop.
type Service struct {
	Store        *Store
	Orchestrator *Orchestrator
	Workers      *WorkerService
	// MaxWorkers is how many assignment workers may run concurrently. Zero
	// means one (the conservative default for callers that build a Service
	// directly).
	MaxWorkers int
	// DisableInitialExploration skips the bootstrap discovery pass. The zero
	// value preserves the historical behavior (explore first); the server sets
	// it when the configured bootstrap budget is zero.
	DisableInitialExploration bool
	// BootstrapBudget is the soft budget for the initial exploration pass.
	// Zero means no soft budget.
	BootstrapBudget time.Duration
	// BatchStopped lets a commander stop a running batch from claiming new
	// assignments without killing workers already in flight.
	BatchStopped func() bool
	// BatchFailureLimit ends the run after this many consecutive batches where
	// every claimed assignment failed. Zero means no limit (the caller opted
	// out explicitly).
	BatchFailureLimit int
	// LastStall explains the last no-progress stop, for the caller to record
	// as the run's terminal reason. Empty when the run ended any other way.
	LastStall    string
	stallPending bool
	// consecutiveBatchFailures is reset by any successful batch.
	consecutiveBatchFailures int

	// Wake signals are per run and coalescing (capacity 1). The hint endpoint
	// calls Wake so the planner re-reads the hint while the current worker
	// batch keeps running.
	wakeMu sync.Mutex
	wakes  map[string]chan struct{}
	// plannerMu makes the "one planner at a time per service/run" invariant
	// explicit even though Run drives both the normal and wake paths.
	plannerMu sync.Mutex
	// onClaimGateClosed is a test seam invoked after the terminal check closes
	// new claims but before it drains a pending wake. Production leaves it nil.
	onClaimGateClosed func()
}

// Wake asks a running Service to run one planner pass for runID as soon as
// possible. It never cancels or interrupts worker assignments; it is a no-op
// when that run is not currently being serviced. Multiple wakes coalesce.
func (s *Service) Wake(runID string) {
	if s == nil || strings.TrimSpace(runID) == "" {
		return
	}
	s.wakeMu.Lock()
	ch := s.wakes[runID]
	s.wakeMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *Service) registerWake(runID string) chan struct{} {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	if s.wakes == nil {
		s.wakes = map[string]chan struct{}{}
	}
	// Reuse an existing channel so a wake queued between registration calls is
	// not dropped and duplicate Run calls for one run share one signal.
	if existing, ok := s.wakes[runID]; ok && existing != nil {
		return existing
	}
	ch := make(chan struct{}, 1)
	s.wakes[runID] = ch
	return ch
}

func (s *Service) unregisterWake(runID string, ch chan struct{}) {
	s.wakeMu.Lock()
	if current := s.wakes[runID]; current == ch {
		delete(s.wakes, runID)
	}
	s.wakeMu.Unlock()
}

// consumeWake drains all currently pending wake signals and reports whether it
// saw at least one. Wakes are coalescing, so this can consume a burst.
func consumeWake(ch chan struct{}) bool {
	saw := false
	for {
		select {
		case <-ch:
			saw = true
		default:
			return saw
		}
	}
}

func appendPlan(plans *[]Plan, plan Plan) {
	*plans = append(*plans, plan)
	if len(*plans) > maxReturnedPlans {
		*plans = (*plans)[len(*plans)-maxReturnedPlans:]
	}
}

// planOnWake runs one planner for an already-observed wake, clears any extra
// pending wakes, and clears a stall request answered by this plan. It does not
// touch workers.
func (s *Service) planOnWake(ctx context.Context, runID string, wakeCh chan struct{}, plans *[]Plan) (Plan, error) {
	// Coalesce a burst that arrived between the wake case and this call.
	consumeWake(wakeCh)
	plan, err := s.runPlan(ctx, runID)
	if err != nil {
		_, _ = s.Store.Append(ctx, Event{
			RunID: runID, Actor: "orchestrator", Kind: EventPlannerFailed,
			Summary: "planner failed on hint wake", Body: err.Error(),
		})
		return Plan{}, err
	}
	appendPlan(plans, plan)
	s.stallPending = false
	// A hint may have arrived while the planner was running; it is already
	// reflected in the hint finding this plan just read, so consume it rather
	// than scheduling a duplicate plan.
	consumeWake(wakeCh)
	return plan, nil
}

// consumeWakePlan handles a wake that landed at a terminal boundary. It returns
// ran=true when it executed a planner, so the caller should continue the loop
// and re-evaluate the terminal condition instead of dropping the hint.
func (s *Service) consumeWakePlan(ctx context.Context, runID string, wakeCh chan struct{}, plans *[]Plan) (ran, goalAchieved bool, err error) {
	if !consumeWake(wakeCh) {
		return false, false, nil
	}
	plan, err := s.planOnWake(ctx, runID, wakeCh, plans)
	if err != nil {
		return true, false, err
	}
	return true, plan.GoalAchieved, nil
}

// stalledReportAfter is how many consecutive no-new-finding rounds trigger a
// stalled report to the planner. It is deliberately a report, not a stop: the
// run has no internal end condition other than goal achieved, no claimable
// work, or an external cancel. The platform round boundary is the real clock.
const stalledReportAfter = 3

// EnsureGoalForRun seeds a timeline goal from the legacy run's target and
// objective. The goal is not a graph node; it is the acceptance condition.
func EnsureGoalForRun(ctx context.Context, st *Store, run store.Run) (Goal, error) {
	if err := ensureRunOrigin(ctx, st, run); err != nil {
		return Goal{}, err
	}
	description := firstNonEmpty(run.Objective, run.Title, run.Target)
	if description == "" {
		return Goal{}, fmt.Errorf("timeline: run has no goal")
	}
	acceptance := firstNonEmpty(run.Acceptance, run.Objective)
	return st.EnsureGoal(ctx, run.ID, description, acceptance)
}

// ensureRunOrigin records the run's starting scope once. The scope is the
// origin the agent begins from; it is not a goal and is never overwritten.
func ensureRunOrigin(ctx context.Context, st *Store, run store.Run) error {
	existing, err := st.List(ctx, run.ID, Filter{Kinds: []string{EventRunStarted}, Limit: 1})
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return nil
	}
	body := firstNonEmpty(run.Scope, run.Target, run.Authorization)
	if body == "" {
		body = "run started"
	}
	if auth := strings.TrimSpace(run.Authorization); auth != "" && auth != body {
		body += "\n\nAuthorization: " + auth
	}
	_, err = st.appendRunOrigin(ctx, Event{
		RunID: run.ID, Actor: "human", Kind: EventRunStarted,
		Target: run.Target, Summary: "起点", Body: body,
	})
	if err != nil && !isUniqueConstraint(err) {
		return err
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// originScope reads the run's starting origin from the run_started event. The
// body is preferred because it contains the scope plus any authorization note.
func originScope(ctx context.Context, st *Store, runID string) string {
	if st == nil {
		return ""
	}
	origin, err := st.Origin(ctx, runID)
	if err != nil {
		return ""
	}
	if scope := strings.TrimSpace(origin.Body); scope != "" && scope != "run started" {
		return scope
	}
	return strings.TrimSpace(origin.Target)
}

// RunOnce runs the orchestrator once and then at most one worker assignment.
func (s *Service) RunOnce(ctx context.Context, runID, workerID string) (Plan, bool, error) {
	if s == nil || s.Orchestrator == nil || s.Workers == nil {
		return Plan{}, false, fmt.Errorf("timeline: incomplete service")
	}
	plan, err := s.Orchestrator.RunOnce(ctx, runID)
	if err != nil {
		return Plan{}, false, err
	}
	ran, err := s.Workers.RunOnce(ctx, runID, workerID)
	return plan, ran, err
}

// Run drives the orchestrator and workers until the goal is achieved, no
// claimable work remains, the caller cancels, or a step fails. There is no
// turn budget: the agent keeps going as long as it is making progress toward
// the goal.
func (s *Service) runLegacy(ctx context.Context, runID, workerID string) ([]Plan, int, error) {
	if s == nil || s.Store == nil || s.Orchestrator == nil || s.Workers == nil {
		return nil, 0, fmt.Errorf("timeline: incomplete service")
	}
	s.LastStall = ""
	if s.BatchStopped != nil && s.Workers != nil {
		// The worker service checks this before every claim too, so a pause
		// that lands during a planner call stops the next batch instead of
		// running it in full.
		s.Workers.StopRequested = s.BatchStopped
	}
	plans := []Plan{}
	ranCount := 0
	lastFindingCount := -1
	stalledRounds := 0
	forcePlanNext := false
	leaseWaitNotified := false
	wakeCh := s.registerWake(runID)
	defer s.unregisterWake(runID, wakeCh)
	for {
		if err := ctx.Err(); err != nil {
			return plans, ranCount, err
		}
		// Do not consume a wake yet: when pending/running assignments exist the
		// batch must claim them first. A batch's own wake handling covers hints
		// that arrive while it is running.
		forcePlan := forcePlanNext
		if s.BatchStopped != nil && s.BatchStopped() {
			_, _ = s.Store.Append(ctx, Event{
				RunID: runID, Actor: "orchestrator", Kind: EventMessage,
				Summary: "batch paused",
				Body:    "the commander stopped the batch; in-flight workers were left running",
			})
			// forcePlan was drained at the top of this round, so the channel is
			// empty here. Run that planner before honoring the pause, then let
			// the next iteration return (unless another wake arrived).
			if forcePlan {
				if _, err := s.planOnWake(ctx, runID, wakeCh, &plans); err != nil {
					return plans, ranCount, err
				}
				continue
			}
			ran, _, wakeErr := s.consumeWakePlan(ctx, runID, wakeCh, &plans)
			if wakeErr != nil {
				return plans, ranCount, wakeErr
			}
			if ran {
				continue
			}
			return plans, ranCount, nil
		}
		goal, err := s.Store.Goal(ctx, runID)
		if err != nil {
			return plans, ranCount, err
		}
		if goal.Status == GoalAchieved && !forcePlan {
			// Do not drop a hint that arrived just before this terminal check.
			ran, _, wakeErr := s.consumeWakePlan(ctx, runID, wakeCh, &plans)
			if wakeErr != nil {
				return plans, ranCount, wakeErr
			}
			if ran {
				continue
			}
			return plans, ranCount, nil
		}
		if goal.Status != GoalAchieved {
			if err := s.ensureBootstrap(ctx, runID); err != nil {
				return plans, ranCount, err
			}
		}
		should, state, err := s.shouldPlan(ctx, runID)
		if err != nil {
			return plans, ranCount, err
		}
		if state.OpenAssignments > 0 {
			// Claim first. Planning is deferred until the queue drains, except
			// for an unplanned goal candidate: it is a decision signal that must
			// keep its "stop new claims" semantics.
			should = s.unplannedGoalCandidate(ctx, runID)
		} else {
			if !forcePlan && consumeWake(wakeCh) {
				forcePlan = true
			}
			if s.stallPending {
				// A stalled report is coordination, not a stop. Wake the planner
				// so it can decide; the checkpoint below prevents a re-plan loop
				// when the planner answers with no material change.
				should = true
				s.stallPending = false
			}
			if forcePlan {
				should = true
				s.stallPending = false
			}
		}
		if should {
			plan, err := s.runPlan(ctx, runID)
			if err != nil {
				_, _ = s.Store.Append(ctx, Event{
					RunID: runID, Actor: "orchestrator", Kind: EventPlannerFailed,
					Summary: "planner failed", Body: err.Error(),
				})
				if ctxErr := ctx.Err(); ctxErr != nil {
					return plans, ranCount, ctxErr
				}
				return plans, ranCount, err
			}
			appendPlan(&plans, plan)
			forcePlanNext = false
			// This plan has consumed the material state (including any hint), so
			// pending wakes are duplicates and stall coordination is answered.
			consumeWake(wakeCh)
			s.stallPending = false
			if plan.GoalAchieved {
				return plans, ranCount, nil
			}
		} else if state.OpenAssignments == 0 {
			ran, _, wakeErr := s.consumeWakePlan(ctx, runID, wakeCh, &plans)
			if wakeErr != nil {
				return plans, ranCount, wakeErr
			}
			if ran {
				continue
			}
			return plans, ranCount, nil
		}

		// A pause may have arrived while the planner was reading the timeline.
		// Check again before claiming: the API already answered {paused:true},
		// so running a fresh batch here would break that promise.
		if s.BatchStopped != nil && s.BatchStopped() {
			_, _ = s.Store.Append(ctx, Event{
				RunID: runID, Actor: "orchestrator", Kind: EventMessage,
				Summary: "batch paused",
				Body:    "pause-batch arrived during planning; no new assignment was claimed",
			})
			ran, _, wakeErr := s.consumeWakePlan(ctx, runID, wakeCh, &plans)
			if wakeErr != nil {
				return plans, ranCount, wakeErr
			}
			if ran {
				continue
			}
			return plans, ranCount, nil
		}

		// Run the batch off the scheduler goroutine so a hint wake can run the
		// planner immediately. A hint never cancels in-flight workers; goal
		// completion does (Cairn cancels running tasks when the project stops).
		batchCtx, cancelBatch := context.WithCancel(ctx)
		batchCh := make(chan batchOutcome, 1)
		go func() {
			ran, err := s.Workers.RunBatch(batchCtx, runID, workerID, s.MaxWorkers)
			batchCh <- batchOutcome{ran: ran, err: err}
		}()
		var outcome batchOutcome
		var wakeErr error
		wakeGoalAchieved := false
		externalGoalAchieved := false
		pausedDuringBatch := false
		batchDone := false
		wake := wakeCh
		goalTicker := time.NewTicker(goalPollInterval)
		for !batchDone {
			// Prefer a ready wake over a ready batch so a hint that landed at
			// the same instant is planned rather than left pending.
			if consumeWake(wake) {
				plan, err := s.planOnWake(ctx, runID, wake, &plans)
				if err != nil {
					wakeErr = err
					wake = nil
					continue
				}
				if plan.GoalAchieved {
					wakeGoalAchieved = true
					cancelBatch()
					wake = nil
				}
				continue
			}
			select {
			case outcome = <-batchCh:
				batchDone = true
				// Batch and wake can become ready together; drain the wake
				// before treating the batch as finished.
				if consumeWake(wake) {
					plan, err := s.planOnWake(ctx, runID, wake, &plans)
					if err != nil {
						wakeErr = err
						wake = nil
					} else if plan.GoalAchieved {
						wakeGoalAchieved = true
						cancelBatch()
						wake = nil
					}
				}
			case <-wake:
				plan, err := s.planOnWake(ctx, runID, wake, &plans)
				if err != nil {
					wakeErr = err
					wake = nil
					continue
				}
				if plan.GoalAchieved {
					wakeGoalAchieved = true
					cancelBatch()
					wake = nil
				}
			case <-goalTicker.C:
				// Goal completion wins over a simultaneous pause.
				if goal, err := s.Store.Goal(ctx, runID); err == nil && goal.Status == GoalAchieved {
					externalGoalAchieved = true
					cancelBatch()
					continue
				}
				if s.BatchStopped != nil && s.BatchStopped() {
					// Pause is immediate: cancel in-flight workers instead of
					// waiting for the current long assignment to finish.
					pausedDuringBatch = true
					cancelBatch()
				}
			case <-ctx.Done():
				// Cancel the batch and do not release run locks while a worker
				// is still in flight.
				cancelBatch()
				select {
				case <-batchCh:
				case <-time.After(batchCancelGrace):
					_, _ = s.Store.Append(context.WithoutCancel(ctx), Event{
						RunID: runID, Actor: "orchestrator", Kind: EventMessage,
						Summary: "worker batch did not stop after cancellation",
						Body:    fmt.Sprintf("waited %s after ctx cancellation", batchCancelGrace),
					})
					_, _ = s.Store.ReleaseRunAssignments(context.WithoutCancel(ctx), runID)
					goalTicker.Stop()
					return plans, ranCount, fmt.Errorf("timeline: worker batch did not stop after cancellation: %w", ctx.Err())
				}
				// Release any assignment the batch could not unwind so a resume
				// does not find a permanently leased row.
				_, _ = s.Store.ReleaseRunAssignments(context.WithoutCancel(ctx), runID)
				goalTicker.Stop()
				return plans, ranCount, ctx.Err()
			}
		}
		goalTicker.Stop()
		cancelBatch()
		if wakeErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return plans, ranCount, ctxErr
			}
			return plans, ranCount, wakeErr
		}
		ran, err := outcome.ran, outcome.err
		ranCount += ran
		// The goal may have been achieved externally at the same instant the
		// batch completed (or failed), so the ticker's flag can still be false
		// here. Re-read once: a closed goal means run success, not a batch error.
		if !wakeGoalAchieved && !externalGoalAchieved {
			if goal, gerr := s.Store.Goal(ctx, runID); gerr == nil && goal.Status == GoalAchieved {
				externalGoalAchieved = true
			}
		}
		if wakeGoalAchieved || externalGoalAchieved {
			return plans, ranCount, nil
		}
		if pausedDuringBatch {
			_, _ = s.Store.Append(ctx, Event{
				RunID: runID, Actor: "orchestrator", Kind: EventMessage,
				Summary: "batch paused",
				Body:    "the commander paused the batch; in-flight workers were canceled and no new work was claimed",
			})
			return plans, ranCount, nil
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return plans, ranCount, ctxErr
			}
			var batchFailure *BatchFailureError
			if errors.As(err, &batchFailure) {
				s.consecutiveBatchFailures++
				if limit := s.BatchFailureLimit; limit > 0 && s.consecutiveBatchFailures >= limit {
					return plans, ranCount, fmt.Errorf(
						"timeline: %d consecutive all-failed batches, last: %w",
						s.consecutiveBatchFailures, batchFailure.Err)
				}
				// A single all-failed batch is not fatal: ask the planner for a
				// new direction on the next scheduler round.
				forcePlanNext = true
				continue
			}
			return plans, ranCount, err
		}
		s.consecutiveBatchFailures = 0
		if ran == 0 {
			// No claimable work and no material change can wake the planner.
			// If a hint wake arrived at this boundary, plan it before exiting.
			planned, _, wakeErr := s.consumeWakePlan(ctx, runID, wakeCh, &plans)
			if wakeErr != nil {
				return plans, ranCount, wakeErr
			}
			if planned {
				continue
			}
			// Open assignments may be leased to a worker that is still alive.
			// Wait for the nearest lease to expire (or a hint/pause/goal) and
			// retry instead of returning and leaving the run idle for 30min.
			if current, stateErr := s.Store.PlanState(ctx, runID); stateErr == nil && current.OpenAssignments > 0 {
				if !leaseWaitNotified {
					_, _ = s.Store.Append(ctx, Event{
						RunID: runID, Actor: "orchestrator", Kind: EventMessage,
						Summary: "waiting for leased assignments",
						Body:    "no claimable assignment right now; waiting for the current lease to expire before retrying",
					})
					leaseWaitNotified = true
				}
				timer := time.NewTimer(s.nextLeaseWait(ctx, runID))
				select {
				case <-ctx.Done():
					timer.Stop()
					return plans, ranCount, ctx.Err()
				case <-wakeCh:
					timer.Stop()
					if _, err := s.planOnWake(ctx, runID, wakeCh, &plans); err != nil {
						return plans, ranCount, err
					}
				case <-timer.C:
				}
				continue
			}
			leaseWaitNotified = false
			return plans, ranCount, nil
		}
		leaseWaitNotified = false
		if s.BatchStopped != nil && s.BatchStopped() {
			planned, _, wakeErr := s.consumeWakePlan(ctx, runID, wakeCh, &plans)
			if wakeErr != nil {
				return plans, ranCount, wakeErr
			}
			if planned {
				continue
			}
			return plans, ranCount, nil
		}
		state, err = s.Store.PlanState(ctx, runID)
		if err != nil {
			return plans, ranCount, err
		}
		if state.FindingCount > lastFindingCount {
			lastFindingCount = state.FindingCount
			stalledRounds = 0
			continue
		}
		stalledRounds++
		if stalledRounds >= stalledReportAfter {
			s.reportStall(ctx, runID, stalledRounds)
			stalledRounds = 0
		}
	}
}

// runPlan is the one planner entry point for both the normal scheduler round
// and a hint wake. The mutex guarantees a run never has two planners in flight
// even if a caller invokes both paths concurrently.
func (s *Service) runPlan(ctx context.Context, runID string) (Plan, error) {
	s.plannerMu.Lock()
	defer s.plannerMu.Unlock()
	// Snapshot before the planner reads/writes: findings or candidates that
	// land while the planner is running must remain "new" for the next
	// shouldPlan, not be swallowed into this checkpoint.
	before, err := s.Store.PlanState(ctx, runID)
	if err != nil {
		return Plan{}, err
	}
	plan, err := s.Orchestrator.RunOnce(ctx, runID)
	if err != nil {
		return Plan{}, err
	}
	// Keep the handover brief in step with the new plan. It is derived data; a
	// failure here must not fail the run. An empty plan note preserves the
	// previous handover instead of wiping it.
	nextBrief := plan.Note
	if strings.TrimSpace(nextBrief) == "" {
		if previous, berr := s.Store.Brief(ctx, runID); berr == nil {
			nextBrief = previous.Next
		}
	}
	if brief, berr := BuildBrief(ctx, s.Store, runID, nextBrief); berr == nil {
		_, _ = s.Store.SaveBrief(ctx, brief)
	}
	// Use the pre-plan baseline for the material counters, but the post-plan
	// open-assignment count: the assignments this plan just created are the
	// baseline for the next completion check, not a "new change".
	after, err := s.Store.PlanState(ctx, runID)
	if err != nil {
		return Plan{}, err
	}
	// The persistent pool may claim (and even finish) the assignments this plan
	// just created before the post-plan snapshot runs. Recording the live zero
	// would make the next scheduler round look idle and stop the run before the
	// planner or the stall path could reconsider the failed work. Keep a
	// one-unit baseline for work this plan created so the checkpoint drains only
	// after a round that had no new work to claim; a later no-op plan records the
	// true zero and lets the run end.
	openAssignments := after.OpenAssignments
	if openAssignments == 0 && plan.CreatedAssignments > 0 {
		openAssignments = 1
	}
	if err := s.Store.SaveCheckpoint(ctx, Checkpoint{
		RunID: after.RunID, LastSeq: before.LastSeq, FindingCount: before.FindingCount,
		OpenAssignments: openAssignments, BootstrapDone: before.BootstrapDone,
		GoalStatus: before.GoalStatus,
	}); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// nextLeaseWait returns how long to sleep before retrying a claim: the nearest
// running lease expiry, capped at one second so pause/goal/wake stay
// responsive. Zero/unknown leases fall back to a short retry.
func (s *Service) nextLeaseWait(ctx context.Context, runID string) time.Duration {
	assignments, err := s.Store.Assignments(ctx, runID, AssignmentRunning)
	if err != nil || len(assignments) == 0 {
		return time.Second
	}
	wait := time.Second
	for _, assignment := range assignments {
		claimed, err := time.Parse(time.RFC3339Nano, assignment.ClaimedAt)
		if err != nil {
			continue
		}
		remaining := time.Until(claimed.Add(DefaultAssignmentLease))
		if remaining < 10*time.Millisecond {
			remaining = 10 * time.Millisecond
		}
		if remaining < wait {
			wait = remaining
		}
	}
	return wait
}

// unplannedGoalCandidate reports whether the newest candidate is newer than
// the planner checkpoint. It is used only to keep candidate stop-claims
// semantics when pending work would otherwise defer planning.
func (s *Service) unplannedGoalCandidate(ctx context.Context, runID string) bool {
	candidate, err := s.Store.LatestGoalCandidate(ctx, runID)
	if err != nil {
		return false
	}
	checkpoint, err := s.Store.Checkpoint(ctx, runID)
	if errors.Is(err, ErrNotFound) {
		return true
	}
	if err != nil {
		return false
	}
	return candidate.Seq > checkpoint.LastSeq
}

// reportStall reports that consecutive scheduler rounds produced no new
// finding. It never terminates the run or the worker: it posts a broadcast (or
// a plain timeline event when team ops are off) and wakes the planner, which
// decides whether to stop, swap, downgrade or wrap up.
func (s *Service) reportStall(ctx context.Context, runID string, rounds int) {
	text := fmt.Sprintf("%d scheduler rounds produced no new finding; workers may be stuck or looping. Not terminated — commander decides.", rounds)
	if s.Workers != nil && s.Workers.Team.Enabled {
		if _, err := s.Store.PostMessage(ctx, Message{
			RunID: runID, Actor: "team-monitor", Kind: TeamPostStalled,
			Visibility: VisibilityBroadcast, Domain: MessageDomain(TeamPostStalled), Text: text,
		}); err == nil {
			s.stallPending = true
			return
		}
	}
	_, _ = s.Store.Append(ctx, Event{
		RunID: runID, Actor: "orchestrator", Kind: EventMessage,
		Summary: "stalled report", Body: text,
	})
	s.stallPending = true
}

// shouldPlan mirrors Cairn's reason checkpoint: plan only when the material
// world changed, not merely because a worker wrote a message.
func (s *Service) shouldPlan(ctx context.Context, runID string) (bool, PlanState, error) {
	state, err := s.Store.PlanState(ctx, runID)
	if err != nil {
		return false, state, err
	}
	if !state.BootstrapDone {
		if !s.DisableInitialExploration {
			return false, state, nil
		}
	}
	checkpoint, err := s.Store.Checkpoint(ctx, runID)
	if errors.Is(err, ErrNotFound) {
		return true, state, nil
	}
	if err != nil {
		return false, state, err
	}
	// A goal candidate is a decision signal: the planner must run before the
	// scheduler claims another assignment. The planner still decides whether
	// the goal is actually achieved.
	if candidate, cerr := s.Store.LatestGoalCandidate(ctx, runID); cerr == nil {
		if candidate.Seq > checkpoint.LastSeq {
			return true, state, nil
		}
	} else if !errors.Is(cerr, ErrNotFound) {
		return false, state, cerr
	}
	if checkpoint.GoalStatus != state.GoalStatus {
		return true, state, nil
	}
	if state.FindingCount > checkpoint.FindingCount {
		return true, state, nil
	}
	if checkpoint.OpenAssignments > 0 && state.OpenAssignments == 0 {
		return true, state, nil
	}
	return false, state, nil
}

// ensureBootstrap seeds exactly one first-attempt assignment before the
// planner is allowed to plan. The attempt has the full toolset: it may solve
// the challenge directly, or leave an inventory for the planner.
func (s *Service) ensureBootstrap(ctx context.Context, runID string) error {
	if s.DisableInitialExploration {
		// Initial exploration is off: go straight to the planner.
		return nil
	}
	if s.Workers != nil && s.BootstrapBudget > 0 {
		// The bootstrap pass gets its own soft budget; zero means none.
		s.Workers.BootstrapBudget = s.BootstrapBudget
	}
	state, err := s.Store.PlanState(ctx, runID)
	if err != nil {
		return err
	}
	if state.BootstrapDone {
		return nil
	}
	assignments, err := s.Store.Assignments(ctx, runID, "")
	if err != nil {
		return err
	}
	for _, assignment := range assignments {
		if assignment.Phase != AssignmentPhaseBootstrap {
			continue
		}
		switch assignment.Status {
		case AssignmentDone:
			_, err = s.Store.Append(ctx, Event{
				RunID: runID, Actor: "orchestrator", Kind: EventBootstrapDone,
				Target: assignment.Target, Summary: "bootstrap completed",
				Body: "replayed from the assignment status\n\n" + assignment.Objective,
			})
			return err
		case AssignmentFailed:
			_, err = s.Store.Append(ctx, Event{
				RunID: runID, Actor: "orchestrator", Kind: EventBootstrapFailed,
				Target: assignment.Target, Summary: "bootstrap failed",
				Body: "replayed from the assignment status\n\n" + assignment.Objective,
			})
			return err
		default:
			return nil
		}
	}
	origin, _ := s.Store.Origin(ctx, runID)
	target := strings.TrimSpace(origin.Target)
	scope := originScope(ctx, s.Store, runID)
	if target == "" {
		target = scope
	}
	if target == "" {
		target = "workspace"
	}
	objective := "Bootstrap: this is the first attempt, with the full toolset. Try to solve the challenge directly; if it is reachable now, produce a result with raw evidence. If not, leave a compact inventory: entry points, technology stack, authentication surface, unknowns, leads and negative paths."
	assignment, err := s.Store.Assign(ctx, runID, AssignmentDraft{
		Target: target, Objective: objective, Context: scope, Phase: AssignmentPhaseBootstrap,
	})
	if err != nil {
		return err
	}
	_, err = s.Store.Append(ctx, Event{
		RunID: runID, Actor: "orchestrator", Kind: EventBootstrapSeeded,
		Target: assignment.Target, Summary: objective, Body: scope,
	})
	return err
}

const maxReturnedPlans = 50

func assignmentKey(target, objective string, from []string) string {
	ids := append([]string(nil), from...)
	sort.Strings(ids)
	return clean(target) + "\x00" + clean(objective) + "\x00" + strings.Join(ids, ",")
}
