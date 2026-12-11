package timeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// applyPlanCancellations turns planner control ids into assignment control
// events and cancels the matching running worker contexts. It never writes a
// dead-end finding.
func (s *Service) applyPlanCancellations(ctx context.Context, runID string, plan Plan) error {
	for _, id := range plan.CancelAssignments {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		err := s.Store.CancelAssignment(ctx, runID, id, "planner canceled assignment")
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
			// Already gone/done; cancellation is advisory.
			continue
		}
		if err != nil {
			return err
		}
		if s.Workers != nil {
			s.Workers.CancelAssignment(id)
		}
	}
	return nil
}

// poolStopGrace bounds how long Run waits for the pool to unwind after the
// pool context is canceled. It is a variable so tests can prove the
// non-silent terminal path without waiting the production grace.
var poolStopGrace = batchCancelGrace

// waitPool cancels the worker pool and waits for all slots to unwind. It
// returns false when the bounded grace expired.
func waitPool(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-time.After(poolStopGrace):
		return false
	}
}

// isPoolCancellation reports whether an attempt error is just the pool or run
// being torn down. Those errors are not assignment failures and must never
// count toward the all-failed limit or mint a batch_failed event.
func isPoolCancellation(err error, poolCtx context.Context) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return poolCtx.Err() != nil
}

// Run is the persistent scheduler: a fixed worker pool claims assignments
// continuously while the main loop only plans, waits for wakes, and makes
// terminal decisions. Planner latency therefore never blocks claim.
func (s *Service) Run(ctx context.Context, runID, workerID string) ([]Plan, int, error) {
	if s == nil || s.Store == nil || s.Orchestrator == nil || s.Workers == nil {
		return nil, 0, fmt.Errorf("timeline: incomplete service")
	}
	s.LastStall = ""
	s.Workers.StopRequested = s.BatchStopped
	s.consecutiveBatchFailures = 0
	plans := []Plan{}
	var plansMu sync.Mutex
	appendPlanLocked := func(plan Plan) {
		plansMu.Lock()
		appendPlan(&plans, plan)
		plansMu.Unlock()
	}
	plansSnapshot := func() []Plan {
		plansMu.Lock()
		defer plansMu.Unlock()
		out := make([]Plan, len(plans))
		copy(out, plans)
		return out
	}

	poolCtx, cancelPool := context.WithCancel(ctx)
	poolState := &batchState{}
	poolWorkerCtx := withBatchState(poolCtx, poolState)
	workSignal := make(chan struct{}, 1)
	activity := make(chan struct{}, 1)
	signalWork := func() {
		select {
		case workSignal <- struct{}{}:
		default:
		}
	}

	// Pool bookkeeping. mu guards the claim gate (inflight/closed) and the
	// attempt-epoch counters. An epoch is one burst of claims that completes
	// while no other slot is running; it is "all failed" only when it contains
	// at least one failure and no success at all.
	var mu sync.Mutex
	ranCount := 0
	inflight := 0
	closed := false
	epochSucceeded := 0
	epochFailed := 0
	allFailedRounds := 0
	var lastFailure error
	var poolErr error
	limit := s.BatchFailureLimit

	getPoolErr := func() error {
		mu.Lock()
		defer mu.Unlock()
		return poolErr
	}
	ranTotal := func() int {
		mu.Lock()
		defer mu.Unlock()
		return ranCount
	}
	inFlight := func() int {
		mu.Lock()
		defer mu.Unlock()
		return inflight
	}
	// closeClaimGate atomically refuses new claims. Once it returns true no
	// slot can start a claim, so a terminal decision cannot race one. A queued
	// activity signal means a claim just finished and still needs a planner
	// evaluation, so it keeps the gate open.
	closeClaimGate := func() bool {
		mu.Lock()
		defer mu.Unlock()
		if inflight > 0 || closed {
			return false
		}
		// activity is only sent while mu is held, so checking it here cannot
		// race a fresh completion.
		if len(activity) > 0 {
			return false
		}
		closed = true
		return true
	}
	openClaimGate := func() {
		mu.Lock()
		closed = false
		mu.Unlock()
	}

	workers := s.MaxWorkers
	if workers <= 0 {
		workers = 1
	}
	// waitIdle parks a slot without retiring it. Slots must survive a temporary
	// claim-gate close, otherwise a terminal wake that reopens the gate leaves
	// pending work with no slot alive to claim it. Only pool cancellation ends a
	// slot.
	waitIdle := func() bool {
		select {
		case <-workSignal:
			return true
		case <-time.After(200 * time.Millisecond):
			return true
		case <-poolCtx.Done():
			return false
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			slotID := fmt.Sprintf("%s-%d", workerID, index+1)
			for {
				if poolCtx.Err() != nil {
					return
				}
				if s.BatchStopped != nil && s.BatchStopped() {
					return
				}
				if poolState.Stopped() {
					if !waitIdle() {
						return
					}
					continue
				}
				mu.Lock()
				if closed {
					mu.Unlock()
					if !waitIdle() {
						return
					}
					continue
				}
				inflight++
				mu.Unlock()

				did, err := s.Workers.RunOnce(poolWorkerCtx, runID, slotID)

				mu.Lock()
				if did {
					ranCount++
				}
				inflight--
				canceled := closed || poolCtx.Err() != nil
				notify := did
				if canceled {
					// A teardown (goal/pause/ctx/limit) cancels in-flight
					// attempts. Their context errors are not assignment
					// failures and must not produce batch_failed noise.
					epochSucceeded, epochFailed = 0, 0
				} else if err == nil {
					if did {
						epochSucceeded++
					}
				} else if !isPoolCancellation(err, poolCtx) {
					epochFailed++
					lastFailure = err
					notify = true
				}
				writeBatchFailed := false
				if !canceled && inflight == 0 && (epochSucceeded > 0 || epochFailed > 0) {
					if epochFailed > 0 && epochSucceeded == 0 {
						allFailedRounds++
						writeBatchFailed = true
						if limit > 0 && allFailedRounds >= limit && poolErr == nil {
							poolErr = fmt.Errorf("timeline: %d consecutive all-failed batches, last: %w", allFailedRounds, lastFailure)
						}
					} else if epochSucceeded > 0 {
						// Any success in the epoch breaks the consecutive
						// all-failed run; fast failures in sibling slots while a
						// healthy assignment is still running never count.
						allFailedRounds = 0
					}
					epochSucceeded, epochFailed = 0, 0
				}
				terminal := poolErr != nil
				var batchFailure error
				if writeBatchFailed {
					batchFailure = lastFailure
				}
				if notify {
					select {
					case activity <- struct{}{}:
					default:
					}
				}
				mu.Unlock()

				if batchFailure != nil {
					_, _ = s.Store.Append(context.WithoutCancel(ctx), Event{
						RunID: runID, Actor: "orchestrator", Kind: EventBatchFailed,
						Summary: "every assignment in the batch failed", Body: batchFailure.Error(),
					})
				}
				if terminal {
					cancelPool()
					return
				}
				if err != nil {
					if poolCtx.Err() != nil {
						return
					}
					continue
				}
				if did {
					continue
				}
				select {
				case <-workSignal:
				case <-time.After(200 * time.Millisecond):
				case <-poolCtx.Done():
					return
				}
			}
		}(i)
	}
	poolDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(poolDone)
	}()
	// stopPool tears the claim gate down and waits for every slot to unwind.
	// Callers must honor false: returning success while a slot still runs would
	// let it write the timeline after the run was reported complete.
	stopPool := func() bool {
		mu.Lock()
		closed = true
		mu.Unlock()
		cancelPool()
		return waitPool(poolDone)
	}
	defer cancelPool()

	// finish is the one terminal exit: it stops the pool and, when the pool did
	// not stop inside the grace, releases the leases and returns an error
	// instead of silently reporting success.
	finish := func(reason string, retErr error) ([]Plan, int, error) {
		if stopPool() {
			return plansSnapshot(), ranTotal(), retErr
		}
		_, _ = s.Store.ReleaseRunAssignments(context.WithoutCancel(ctx), runID)
		stopErr := fmt.Errorf("timeline: worker pool did not stop after %s", reason)
		if retErr != nil {
			return plansSnapshot(), ranTotal(), errors.Join(retErr, stopErr)
		}
		return plansSnapshot(), ranTotal(), stopErr
	}

	wakeCh := s.registerWake(runID)
	defer s.unregisterWake(runID, wakeCh)
	lastFindingCount := -1
	stalledRounds := 0
	leaseWaitNotified := false
	forcePlanNext := false
	pendingActivity := false

	for {
		if err := ctx.Err(); err != nil {
			return finish("run cancellation", err)
		}
		if err := getPoolErr(); err != nil {
			return finish("the consecutive failure limit", err)
		}
		// Account for claims that completed since the last scheduler round. A
		// claim without a new finding is still progress: the planner must get a
		// chance to redirect before "no claimable work" can end the run.
		attempted := pendingActivity
		pendingActivity = false
		select {
		case <-activity:
			attempted = true
		default:
		}
		if attempted {
			if current, stateErr := s.Store.PlanState(ctx, runID); stateErr == nil {
				if current.FindingCount > lastFindingCount {
					lastFindingCount = current.FindingCount
					stalledRounds = 0
				} else {
					stalledRounds++
					if stalledRounds >= stalledReportAfter {
						s.reportStall(ctx, runID, stalledRounds)
						stalledRounds = 0
					}
				}
			}
			// A completed claim always deserves one planner evaluation: a
			// finding-less failure is exactly the case where the checkpoint can
			// look idle and would otherwise stop the run.
			forcePlanNext = true
		}
		if s.BatchStopped != nil && s.BatchStopped() {
			if consumeWake(wakeCh) || forcePlanNext || s.stallPending {
				plan, err := s.runPlan(ctx, runID)
				if err != nil {
					return finish("planner failure during pause", err)
				}
				appendPlanLocked(plan)
				forcePlanNext = false
				consumeWake(wakeCh)
				s.stallPending = false
				if plan.GoalAchieved {
					return finish("goal achievement", nil)
				}
			}
			_, _ = s.Store.Append(ctx, Event{
				RunID: runID, Actor: "orchestrator", Kind: EventMessage,
				Summary: "batch paused",
				Body:    "the commander stopped the batch; in-flight workers were canceled",
			})
			return finish("pause", nil)
		}
		goal, err := s.Store.Goal(ctx, runID)
		if err != nil {
			return finish("goal read failure", err)
		}
		if goal.Status == GoalAchieved {
			return finish("goal achievement", nil)
		}
		if err := s.ensureBootstrap(ctx, runID); err != nil {
			return finish("bootstrap failure", err)
		}

		should, state, err := s.shouldPlan(ctx, runID)
		if err != nil {
			return finish("plan-state read failure", err)
		}
		if consumeWake(wakeCh) {
			should = true
		}
		if forcePlanNext {
			should = true
		}
		if s.stallPending {
			should = true
			s.stallPending = false
		}
		if should {
			if current, gerr := s.Store.Goal(ctx, runID); gerr == nil && current.Status == GoalAchieved {
				return finish("goal achievement", nil)
			}
			// Snapshot the candidate gate before the planner reads. A Stop that
			// lands during this plan is not in its snapshot and must not be
			// cleared when claims reopen.
			gateGen := poolState.StopGeneration()
			plan, err := s.runPlan(ctx, runID)
			if err != nil {
				_, _ = s.Store.Append(ctx, Event{
					RunID: runID, Actor: "orchestrator", Kind: EventPlannerFailed,
					Summary: "planner failed", Body: err.Error(),
				})
				if ctxErr := ctx.Err(); ctxErr != nil {
					return finish("run cancellation", ctxErr)
				}
				return finish("planner failure", err)
			}
			appendPlanLocked(plan)
			if err := s.applyPlanCancellations(ctx, runID, plan); err != nil {
				return finish("cancellation apply failure", err)
			}
			forcePlanNext = false
			consumeWake(wakeCh)
			s.stallPending = false
			if plan.GoalAchieved {
				return finish("goal achievement", nil)
			}
			// The planner may have taken a while: an external goal or a pause
			// can land during it. Check before reopening claims.
			if current, gerr := s.Store.Goal(ctx, runID); gerr == nil && current.Status == GoalAchieved {
				return finish("goal achievement", nil)
			}
			if s.BatchStopped != nil && s.BatchStopped() {
				continue
			}
			// A candidate that arrived while the planner was running was not in
			// the snapshot that produced this plan. Keep the claim gate closed
			// until the next planner pass consumes it; reopening here would let
			// workers claim work past the candidate decision.
			if s.unplannedGoalCandidate(ctx, runID) {
				forcePlanNext = true
				continue
			}
			if !poolState.ReopenIfGeneration(gateGen) {
				// The same check, done under the batchState lock: a candidate
				// stopped claims between the DB read above and this reopen. The
				// plan did not see it, so keep claims closed for one more pass.
				forcePlanNext = true
				continue
			}
			signalWork()
			continue
		}

		if state.OpenAssignments == 0 {
			// No pending/running row and no claim in flight. Close the gate
			// atomically so a slot cannot start a claim between this check and
			// the terminal decision.
			if inFlight() == 0 && closeClaimGate() {
				if s.onClaimGateClosed != nil {
					s.onClaimGateClosed()
				}
				if consumeWake(wakeCh) {
					// A hint landed at the terminal boundary: answer it first.
					openClaimGate()
					forcePlanNext = true
					continue
				}
				return finish("no claimable work", nil)
			}
			// A slot is still finishing a claim; wait for its verdict instead
			// of stopping on a stale empty snapshot.
			select {
			case <-activity:
				pendingActivity = true
			case <-workSignal:
			case <-time.After(batchStopPollInterval):
			case <-ctx.Done():
			}
			continue
		}
		if !leaseWaitNotified {
			_, _ = s.Store.Append(ctx, Event{
				RunID: runID, Actor: "orchestrator", Kind: EventMessage,
				Summary: "waiting for leased assignments",
				Body:    "workers are running or leased; waiting for them to complete or expire",
			})
			leaseWaitNotified = true
		}
		// Sleep until the nearest lease expiry instead of polling every 200ms:
		// a crashed/foreign lease then becomes claimable at its deadline rather
		// than after an unrelated fixed interval.
		timer := time.NewTimer(s.nextLeaseWait(ctx, runID))
		select {
		case <-activity:
			pendingActivity = true
		case <-workSignal:
		case <-wakeCh:
			forcePlanNext = true
		case <-timer.C:
		case <-poolCtx.Done():
		}
		timer.Stop()
	}
}
