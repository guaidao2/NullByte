package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// StreamConfig is the transport-level stability policy for streaming calls.
//
// A zero FirstTokenTimeout or IdleTimeout disables that deadline; a zero
// MaxRetries disables retrying. config.Default supplies the production
// defaults, so adapters only enforce what they are given.
//
// The first-token deadline starts when the request is sent, so it also covers
// connect and response-header time. The idle deadline only starts after the
// first content/reasoning/tool delta arrives: it measures the gap between
// deltas, not the wait for the first one.
type StreamConfig struct {
	FirstTokenTimeout time.Duration
	IdleTimeout       time.Duration
	MaxRetries        int
	// RetryBudget bounds the retry tail of one logical streaming call: every
	// failed attempt and every backoff counts, but a healthy attempt is never
	// cut by it. The first attempt always runs under the caller's context; the
	// budget only decides whether another attempt may start. Zero means no
	// retry budget. It exists so (1+MaxRetries) attempts cannot multiply the
	// first-token/idle deadlines and consume an assignment or planner budget.
	RetryBudget time.Duration
	// AttemptTimeout bounds how long one attempt may go without meaningful
	// progress: the deadline resets only on a real content/reasoning/tool delta
	// or a protocol start frame (role/message_start/content_block_start), never
	// on an arbitrary parsed frame. A gateway that keeps sending data: {} or
	// usage-only frames therefore cannot extend an attempt forever. It is the
	// backstop for the "both disabled" (0/0) combination; only when
	// first-token, idle and attempt are all zero is an attempt truly unbounded.
	// A retry attempt is additionally clamped to the retry budget that is left,
	// so no single retry can overrun the caller's budget.
	AttemptTimeout time.Duration
}

// Production stream defaults. They are deliberately duplicated as second-based
// numbers in this package's StreamConfigFromSeconds callers in config.Default;
// keep the two in sync.
const (
	DefaultStreamFirstTokenTimeout = 60 * time.Second
	DefaultStreamIdleTimeout       = 90 * time.Second
	DefaultStreamMaxRetries        = 3
	DefaultStreamRetryBudget       = 900 * time.Second
	// DefaultStreamAttemptTimeout is the fallback no-progress cap used when the
	// operator leaves streamAttemptMaxSeconds unset. It is deliberately shorter
	// than the retry budget so one capped attempt still leaves room to retry.
	DefaultStreamAttemptTimeout = 300 * time.Second
	// hardStreamMaxRetries caps a config/API typo. The retry budget also
	// bounds the call, but a huge attempt count would still spin.
	hardStreamMaxRetries = 10
)

// StreamConfigFromSeconds converts UI/config seconds into a StreamConfig.
// Negative values are treated as zero (disabled) here; config.Validate rejects
// them at the API boundary before they reach this point.
func StreamConfigFromSeconds(firstToken, idle, retries, retryBudget, attemptMax int) StreamConfig {
	cfg := StreamConfig{MaxRetries: retries}
	if firstToken > 0 {
		cfg.FirstTokenTimeout = time.Duration(firstToken) * time.Second
	}
	if idle > 0 {
		cfg.IdleTimeout = time.Duration(idle) * time.Second
	}
	if retryBudget > 0 {
		cfg.RetryBudget = time.Duration(retryBudget) * time.Second
	}
	if attemptMax > 0 {
		cfg.AttemptTimeout = time.Duration(attemptMax) * time.Second
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.MaxRetries > hardStreamMaxRetries {
		cfg.MaxRetries = hardStreamMaxRetries
	}
	return cfg
}

// streamStallError reports a deadline enforced by the adapter, as opposed to a
// server-side HTTP error.
type streamStallError struct {
	Reason  string // "first-token" or "idle"
	Elapsed time.Duration
}

func (e *streamStallError) Error() string {
	return fmt.Sprintf("stream stalled: no %s progress for %s", e.Reason, e.Elapsed.Round(time.Millisecond))
}

// streamFatalError marks a failure that must not be retried even though it
// arrived after a 2xx response (for example a provider error event).
type streamFatalError struct{ err error }

func (e *streamFatalError) Error() string { return e.err.Error() }
func (e *streamFatalError) Unwrap() error { return e.err }

// streamProviderError is an error event delivered inside a 200 SSE stream.
// OpenAI-compatible gateways often use this for upstream overload, rate limits
// and invalid requests. Retryable errors are retried; the rest fail the call
// instead of being mistaken for a successful empty response.
type streamProviderError struct {
	Message   string
	Type      string
	Code      string
	Retryable bool
}

func (e *streamProviderError) Error() string {
	label := strings.TrimSpace(e.Type)
	if label == "" {
		label = strings.TrimSpace(e.Code)
	}
	if label == "" {
		label = "provider error"
	}
	message := strings.TrimSpace(e.Message)
	if message == "" {
		return "stream error event: " + label
	}
	return "stream error event: " + label + ": " + message
}

// streamProviderErrorRetryable classifies provider error events. Rate limits,
// upstream overload and 5xx-like codes are transient; auth/invalid-request
// errors are not.
func streamProviderErrorRetryable(code, kind string) bool {
	joined := strings.ToLower(strings.TrimSpace(code) + " " + strings.TrimSpace(kind))
	for _, needle := range []string{"429", "500", "502", "503", "504", "529", "rate_limit", "overload", "server_error", "timeout", "unavailable"} {
		if strings.Contains(joined, needle) {
			return true
		}
	}
	return false
}

// streamAttemptError records whether one attempt can be retried and why.
type streamAttemptError struct {
	err        error
	retryable  bool
	reason     string
	retryAfter time.Duration
}

func (e *streamAttemptError) Error() string { return e.err.Error() }
func (e *streamAttemptError) Unwrap() error { return e.err }

// streamProgress classifies one parsed SSE frame. It separates "the stream is
// alive" (any frame, enough for the first-token deadline) from "the attempt is
// making progress" (a protocol start frame or a real delta, enough to re-arm
// the no-progress attempt deadline). A data: {} keepalive is alive but never
// progress, so it cannot extend an otherwise wedged attempt.
type streamProgress int

const (
	progressAlive streamProgress = iota // parsed frame: first-token liveness only
	progressStart                       // protocol start frame (role/message_start/content_block_start)
	progressDelta                       // real content/reasoning/tool delta
)

// streamWatchdog aborts a stalled attempt by cancelling its context, which
// unblocks the body read.
type streamWatchdog struct {
	cancel   context.CancelFunc
	marks    chan streamProgress
	stopCh   chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	started  time.Time

	mu      sync.Mutex
	stopped bool
	reason  string
	elapsed time.Duration
	firstAt time.Duration
	events  int
	// lastProgress is the wall clock of the newest start frame or real delta,
	// not of an arbitrary frame; the attempt deadline is measured from it.
	lastProgress time.Time
}

func startStreamWatchdog(cancel context.CancelFunc, cfg StreamConfig) *streamWatchdog {
	w := &streamWatchdog{
		cancel:       cancel,
		marks:        make(chan streamProgress, 8),
		stopCh:       make(chan struct{}),
		done:         make(chan struct{}),
		started:      time.Now(),
		lastProgress: time.Now(),
	}
	go w.run(cfg.FirstTokenTimeout, cfg.IdleTimeout, cfg.AttemptTimeout)
	return w
}

func (w *streamWatchdog) run(firstToken, idle, attemptMax time.Duration) {
	defer close(w.done)
	var timer *time.Timer
	var tick <-chan time.Time
	setTimer := func(d time.Duration) {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		if d <= 0 {
			tick = nil
			return
		}
		if timer == nil {
			timer = time.NewTimer(d)
		} else {
			timer.Reset(d)
		}
		tick = timer.C
	}
	// phase is empty while no deadline is armed. It is only set together with
	// an armed timer, so a stale tick can never be mistaken for a stall.
	phase := ""
	if firstToken > 0 {
		phase = "first-token"
		setTimer(firstToken)
	}
	// The attempt deadline is a meaningful-progress backstop, independent of
	// the first-token/idle phases: it re-arms only when a protocol start frame
	// or a real delta arrives, never on an arbitrary parsed frame. That is what
	// lets a healthy generation run for hours while still cutting an attempt
	// that is being kept "alive" by data: {} or usage-only keepalives.
	var attemptTimer *time.Timer
	var attemptTick <-chan time.Time
	stopAttempt := func() {
		if attemptTimer != nil {
			attemptTimer.Stop()
		}
	}
	armAttempt := func(d time.Duration) {
		if attemptMax <= 0 || d <= 0 {
			stopAttempt()
			attemptTick = nil
			return
		}
		if attemptTimer == nil {
			attemptTimer = time.NewTimer(d)
		} else {
			if !attemptTimer.Stop() {
				select {
				case <-attemptTimer.C:
				default:
				}
			}
			attemptTimer.Reset(d)
		}
		attemptTick = attemptTimer.C
	}
	resetAttempt := func() { armAttempt(attemptMax) }
	resetAttempt()
	for {
		select {
		case <-w.stopCh:
			if timer != nil {
				timer.Stop()
			}
			stopAttempt()
			return
		case progress := <-w.marks:
			// Any parsed frame proves the connection and the provider are
			// alive, so it satisfies the first-token deadline. Only a real
			// content/reasoning/tool delta resets the idle deadline; otherwise
			// a keepalive stream could hide a truly silent model forever.
			// Likewise only a protocol start frame or a real delta re-arms the
			// attempt deadline: data: {}, usage-only and empty meta frames are
			// not progress and must not keep a wedged attempt alive.
			if progress == progressDelta || phase == "first-token" {
				if idle > 0 {
					phase = "idle"
					setTimer(idle)
				} else {
					phase = ""
					setTimer(0)
				}
			}
			if progress >= progressStart {
				resetAttempt()
			}
		case <-tick:
			w.mu.Lock()
			fired := !w.stopped && phase != ""
			if fired {
				w.reason = phase
				w.elapsed = time.Since(w.started)
			}
			w.mu.Unlock()
			if fired {
				w.cancel()
				if timer != nil {
					timer.Stop()
				}
				stopAttempt()
				return
			}
		case <-attemptTick:
			// A mark may have recorded progress after the timer fired but
			// before this goroutine ran. Re-arm for the remaining interval
			// instead of cancelling an attempt that just made progress.
			w.mu.Lock()
			sinceProgress := time.Since(w.lastProgress)
			stopped := w.stopped
			w.mu.Unlock()
			if stopped {
				stopAttempt()
				return
			}
			if sinceProgress < attemptMax {
				armAttempt(attemptMax - sinceProgress)
				continue
			}
			w.mu.Lock()
			w.reason = "attempt"
			w.elapsed = sinceProgress
			w.mu.Unlock()
			w.cancel()
			stopAttempt()
			if timer != nil {
				timer.Stop()
			}
			return
		}
	}
}

// mark records one content/reasoning/tool delta: it rearms both the idle and
// the attempt deadline. The counters are updated synchronously so log metadata
// does not depend on the watchdog goroutine's scheduling.
func (w *streamWatchdog) mark() {
	w.recordProgress(progressDelta)
	w.mu.Lock()
	w.events++
	w.mu.Unlock()
	select {
	case w.marks <- progressDelta:
	default:
	}
}

// markStart records a protocol start frame (role / message_start /
// content_block_start). It satisfies the first-token deadline and re-arms the
// attempt deadline, because the provider is actively opening a response rather
// than merely echoing keepalives. It does not reset the idle deadline.
func (w *streamWatchdog) markStart() {
	w.recordProgress(progressStart)
	select {
	case w.marks <- progressStart:
	default:
	}
}

// markAlive records any other parsed SSE data frame. Role-only frames, empty
// deltas, data: {} and usage frames prove the stream is alive but are not
// meaningful progress: they satisfy the first-token deadline only. They do not
// reset idle or the attempt deadline.
func (w *streamWatchdog) markAlive() {
	w.recordProgress(progressAlive)
	select {
	case w.marks <- progressAlive:
	default:
	}
}

func (w *streamWatchdog) recordProgress(kind streamProgress) {
	w.mu.Lock()
	if w.firstAt == 0 {
		w.firstAt = time.Since(w.started)
	}
	if kind >= progressStart {
		w.lastProgress = time.Now()
	}
	w.mu.Unlock()
}

func (w *streamWatchdog) stop() {
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()
	w.stopOnce.Do(func() { close(w.stopCh) })
	<-w.done
}

func (w *streamWatchdog) stall() (string, time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reason, w.elapsed
}

func (w *streamWatchdog) firstTokenLatency() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.firstAt
}

func (w *streamWatchdog) eventCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.events
}

type streamRequestBuilder func(ctx context.Context) (*http.Request, error)

// streamBodyReader parses one SSE body. progress(progressDelta) is a real
// content/reasoning/tool delta (resets idle and attempt); progressStart is a
// protocol start frame (resets attempt, not idle); progressAlive is any other
// parsed data frame, which only satisfies the first-token deadline.
type streamBodyReader func(ctx context.Context, body io.Reader, progress func(streamProgress)) (Response, error)

// streamWithRetry runs one logical streaming call with transport-level
// retries. Retrying is safe for the agent loop because the runner executes tool
// calls only after Chat returns: a discarded attempt never runs a tool.
func streamWithRetry(ctx context.Context, client *http.Client, cfg StreamConfig, label string, build streamRequestBuilder, read streamBodyReader) (Response, error) {
	attempts := cfg.MaxRetries + 1
	if attempts < 1 {
		attempts = 1
	}
	if attempts > hardStreamMaxRetries+1 {
		attempts = hardStreamMaxRetries + 1
	}
	// budgetUsed accumulates only failed attempts and backoff. A healthy,
	// long-running stream is never placed under a derived deadline: the budget
	// decides whether the *next* attempt may start, not how long this one may
	// produce output.
	var budgetUsed time.Duration
	var lastErr error
	tried := 0
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return Response{}, err
		}
		tried = attempt
		started := time.Now()
		// The first attempt is not pre-charged. A retry may only use the
		// budget that is left, and its whole attempt (read included) is
		// clamped to it, so no single retry can overrun the logical call.
		var attemptCap time.Duration
		if attempt > 1 && cfg.RetryBudget > 0 {
			remaining := cfg.RetryBudget - budgetUsed
			if remaining <= 0 {
				lastErr = fmt.Errorf("%s stream retry budget of %s exhausted before attempt %d: %w",
					label, cfg.RetryBudget, attempt, lastErr)
				log.Printf("llm stream %s: giving up reason=retry-budget used=%s next-attempt=%d/%d err=%v",
					label, budgetUsed.Round(time.Millisecond), attempt, attempts, lastErr)
				break
			}
			attemptCap = remaining
		}
		// The attempt runs under the caller's context, plus the retry-budget
		// clamp on retries. The per-attempt first-token/idle/attempt watchdogs
		// (inside streamAttempt) bound a stalled connection.
		result, meta, err := streamAttempt(ctx, client, cfg, label, build, read, attemptCap)
		if err == nil {
			log.Printf("llm stream %s: ok attempt=%d/%d first-token=%s deltas=%d elapsed=%s",
				label, attempt, attempts, durationLabel(meta.firstToken), meta.events,
				time.Since(started).Round(time.Millisecond))
			return result, nil
		}
		lastErr = err
		// Classify against the caller context, not a per-attempt deadline. If
		// the caller also cancelled, this correctly says "cancelled" instead of
		// mistaking our own budget for the cause.
		reason, retryable, retryAfter := streamErrorRetry(ctx, err)
		if !retryable {
			log.Printf("llm stream %s: failed attempt=%d/%d reason=%s elapsed=%s err=%v",
				label, attempt, attempts, reason, time.Since(started).Round(time.Millisecond), err)
			break
		}
		if attempt == attempts {
			log.Printf("llm stream %s: giving up after %d attempt(s) reason=%s elapsed=%s err=%v",
				label, attempt, reason, time.Since(started).Round(time.Millisecond), err)
			break
		}
		delay := retryDelay(attempt-1, retryAfter)
		budgetUsed += time.Since(started)
		if cfg.RetryBudget > 0 && budgetUsed+delay > cfg.RetryBudget {
			lastErr = fmt.Errorf("%s stream retry budget of %s exhausted after %s of failed attempts (next delay %s): %w",
				label, cfg.RetryBudget, budgetUsed.Round(time.Millisecond), delay.Round(time.Millisecond), err)
			log.Printf("llm stream %s: giving up reason=retry-budget failed-for=%s next-delay=%s err=%v",
				label, budgetUsed.Round(time.Millisecond), delay.Round(time.Millisecond), err)
			break
		}
		log.Printf("llm stream %s: retrying attempt=%d/%d reason=%s delay=%s",
			label, attempt, attempts, reason, delay.Round(time.Millisecond))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Response{}, ctx.Err()
		case <-timer.C:
		}
		budgetUsed += delay
	}
	if lastErr == nil {
		lastErr = errors.New("stream failed")
	}
	return Response{}, fmt.Errorf("%s stream failed after %d attempt(s): %w", label, tried, lastErr)
}

type streamAttemptMeta struct {
	firstToken time.Duration
	events     int
}

func streamAttempt(ctx context.Context, client *http.Client, cfg StreamConfig, label string, build streamRequestBuilder, read streamBodyReader, totalCap time.Duration) (Response, streamAttemptMeta, error) {
	meta := streamAttemptMeta{}
	// A retry attempt is clamped to the remaining retry budget (totalCap). The
	// no-progress attempt cap lives in the watchdog and resets on progress, so
	// it never cuts a healthy long stream.
	attemptCtx := ctx
	var cancel context.CancelFunc
	if totalCap > 0 {
		attemptCtx, cancel = context.WithTimeout(ctx, totalCap)
	} else {
		attemptCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	attemptTimeout := cfg.AttemptTimeout
	if totalCap > 0 && (attemptTimeout <= 0 || totalCap < attemptTimeout) {
		attemptTimeout = totalCap
	}
	req, err := build(attemptCtx)
	if err != nil {
		return Response{}, meta, &streamAttemptError{err: err, reason: "build"}
	}
	watch := startStreamWatchdog(cancel, cfg)
	resp, err := client.Do(req)
	if err != nil {
		watch.stop()
		if ctx.Err() != nil {
			return Response{}, meta, ctx.Err()
		}
		if attemptCtx.Err() != nil {
			return Response{}, meta, &streamStallError{Reason: "attempt", Elapsed: attemptTimeout}
		}
		return Response{}, meta, &streamAttemptError{err: err, retryable: true, reason: "connect"}
	}
	defer resp.Body.Close()
	if retryableStatus(resp.StatusCode) {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		watch.stop()
		return Response{}, meta, &streamAttemptError{
			err:        &llmStatusError{Status: resp.Status, Body: truncate(string(raw), 1000)},
			retryable:  true,
			reason:     fmt.Sprintf("status-%d", resp.StatusCode),
			retryAfter: retryAfter,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		watch.stop()
		return Response{}, meta, &streamAttemptError{
			err:       fmt.Errorf("%s %s: %s", label, resp.Status, truncate(string(raw), 2000)),
			retryable: false,
			reason:    fmt.Sprintf("status-%d", resp.StatusCode),
		}
	}
	result, readErr := read(attemptCtx, resp.Body, func(kind streamProgress) {
		switch kind {
		case progressDelta:
			watch.mark()
		case progressStart:
			watch.markStart()
		default:
			watch.markAlive()
		}
	})
	watch.stop()
	meta.firstToken = watch.firstTokenLatency()
	meta.events = watch.eventCount()
	if reason, elapsed := watch.stall(); reason != "" {
		return Response{}, meta, &streamStallError{Reason: reason, Elapsed: elapsed}
	}
	if readErr != nil {
		if ctx.Err() != nil {
			return Response{}, meta, ctx.Err()
		}
		if attemptCtx.Err() != nil {
			return Response{}, meta, &streamStallError{Reason: "attempt", Elapsed: attemptTimeout}
		}
		var providerErr *streamProviderError
		if errors.As(readErr, &providerErr) {
			return Response{}, meta, &streamAttemptError{
				err: readErr, retryable: providerErr.Retryable, reason: "provider-error",
			}
		}
		return Response{}, meta, &streamAttemptError{err: readErr, retryable: true, reason: "read"}
	}
	return result, meta, nil
}

// streamErrorRetry classifies a failed attempt. Only transport failures are
// retryable: a 4xx other than 429 and a provider error event stay fatal.
func streamErrorRetry(ctx context.Context, err error) (reason string, retryable bool, retryAfter time.Duration) {
	if ctx.Err() != nil {
		return "cancelled", false, 0
	}
	var stall *streamStallError
	if errors.As(err, &stall) {
		return "timeout:" + stall.Reason, true, 0
	}
	var fatal *streamFatalError
	if errors.As(err, &fatal) {
		return "provider-error", false, 0
	}
	var attempt *streamAttemptError
	if errors.As(err, &attempt) {
		return attempt.reason, attempt.retryable, attempt.retryAfter
	}
	return "transport", false, 0
}

func durationLabel(d time.Duration) string {
	if d <= 0 {
		return "n/a"
	}
	return d.Round(time.Millisecond).String()
}
