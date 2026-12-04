package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Production builds StreamConfig with StreamConfigFromSeconds(..., retryBudget).
// A 503 followed by a healthy 200 must produce two attempts; before the fix the
// budget wrapper cancelled its own attempt context and every failure was
// misclassified as "retry-budget", so production never retried at all.
func TestStreamRetryBudgetAllowsProductionRetry(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, "upstream down")
			return
		}
		sseHeaders(w)
		writeSSE(w, `{"choices":[{"delta":{"content":"recovered"}}]}`)
		writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := StreamConfigFromSeconds(60, 90, 1, 900, 300)
	p := NewOpenAI(Config{BaseURL: srv.URL, Model: "m", Stream: cfg}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}},
	}, func(string) {})
	if err != nil {
		t.Fatalf("503 must be retried under the production budget: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	if resp.Content != "recovered" {
		t.Fatalf("content = %q", resp.Content)
	}
}

// The budget counts failed attempts and backoff, never a healthy stream. A
// generation that keeps producing deltas for longer than the whole budget must
// not be interrupted.
func TestStreamRetryBudgetDoesNotCutHealthyLongStream(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		sseHeaders(w)
		writeSSE(w, `{"choices":[{"delta":{"content":"first"}}]}`)
		time.Sleep(120 * time.Millisecond)
		writeSSE(w, `{"choices":[{"delta":{"content":" last"}}]}`)
		writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{
			FirstTokenTimeout: time.Second, IdleTimeout: time.Second,
			MaxRetries: 1, RetryBudget: 20 * time.Millisecond,
		},
	}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}},
	}, func(string) {})
	if err != nil {
		t.Fatalf("healthy long stream was cut by the retry budget: %v", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
	if resp.Content != "first last" {
		t.Fatalf("content = %q", resp.Content)
	}
}

// A single capped attempt must not consume the whole retry budget: the old
// 600s > 240s default made every capped attempt "unretryable". With the attempt
// cap shorter than the budget the failed attempt leaves room for another one.
func TestCappedAttemptStillLeavesRoomForRetry(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		sseHeaders(w)
		stallUntilCanceled(r)
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{
			MaxRetries: 3, RetryBudget: 450 * time.Millisecond,
			AttemptTimeout: 100 * time.Millisecond,
		},
	}, srv.Client())
	started := time.Now()
	_, err := p.ChatStream(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}},
	}, func(string) {})
	if err == nil {
		t.Fatal("a permanently silent stream must fail")
	}
	if got := attempts.Load(); got < 2 {
		t.Fatalf("attempts = %d; a capped attempt must still leave room for one retry", got)
	}
	// The retry attempt is clamped to what is left of the budget, so the whole
	// call cannot exceed the budget plus one scheduling/HTTP margin.
	if elapsed := time.Since(started); elapsed > 450*time.Millisecond+2*time.Second {
		t.Fatalf("call ran %s, far beyond the retry budget", elapsed)
	}
}

// A gateway that keeps the SSE connection alive with data: {} frames but never
// produces content must not defeat the attempt cap. Before the fix every parsed
// frame reset the timer, so a 100ms cap never fired while keepalives arrived
// every 50ms; the call hung until the caller's context expired.
func TestAttemptCapIsNotExtendedByEmptyKeepaliveFrames(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		sseHeaders(w)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				fmt.Fprint(w, "data: {}\n\n")
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
		}
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		// First-token and idle are off: the attempt cap is the only bound.
		Stream: StreamConfig{MaxRetries: 0, AttemptTimeout: 100 * time.Millisecond},
	}, srv.Client())
	started := time.Now()
	_, err := p.ChatStream(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}},
	}, func(string) {})
	if err == nil {
		t.Fatal("an attempt fed only empty frames must be aborted by the attempt cap")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("attempt cap did not fire promptly (%s): empty frames kept it alive", elapsed)
	}
	if !strings.Contains(err.Error(), "attempt") {
		t.Fatalf("err = %v, want the attempt-cap explanation", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 (MaxRetries=0)", got)
	}
}

// The attempt cap is a no-progress deadline, not a total wall-clock cap: a
// healthy generation that keeps producing deltas for longer than the cap must
// not be cut, even when both watchdogs are off.
func TestHealthyLongStreamIsNotCutByAttemptCap(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		sseHeaders(w)
		for i := 0; i < 8; i++ {
			writeSSE(w, `{"choices":[{"delta":{"content":"x"}}]}`)
			time.Sleep(40 * time.Millisecond)
		}
		writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		// ~320ms of steady deltas against a 100ms no-progress cap.
		Stream: StreamConfig{MaxRetries: 1, AttemptTimeout: 100 * time.Millisecond},
	}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}},
	}, func(string) {})
	if err != nil {
		t.Fatalf("healthy long stream was cut by the attempt cap: %v", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
	if resp.Content != "xxxxxxxx" {
		t.Fatalf("content = %q", resp.Content)
	}
}

// The retry attempt itself is clamped to the remaining retry budget: a retry
// that would otherwise stream for minutes must stop at the budget boundary.
func TestRetryAttemptIsClampedToRemainingBudget(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		sseHeaders(w)
		// The retry keeps trickling deltas well past the remaining budget.
		for i := 0; i < 30; i++ {
			writeSSE(w, `{"choices":[{"delta":{"content":"y"}}]}`)
			select {
			case <-r.Context().Done():
				return
			case <-time.After(30 * time.Millisecond):
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{
			MaxRetries: 1, RetryBudget: 150 * time.Millisecond,
			// No no-progress cap; only the retry-budget clamp can stop it.
		},
	}, srv.Client())
	started := time.Now()
	if _, err := p.ChatStream(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}},
	}, func(string) {}); err == nil {
		t.Fatal("the retry should have been cut by the remaining budget")
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("retry ran %s; it was not clamped to the remaining budget", elapsed)
	}
}

// The budget still stops a retry storm: failed attempt time plus the next
// backoff is what counts.
func TestStreamRetryBudgetCountsFailedAttempts(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		time.Sleep(25 * time.Millisecond)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{
			FirstTokenTimeout: time.Second, MaxRetries: 10,
			RetryBudget: 60 * time.Millisecond,
		},
	}, srv.Client())
	_, err := p.ChatStream(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}},
	}, func(string) {})
	if err == nil {
		t.Fatal("expected an error after the retry budget")
	}
	if !strings.Contains(err.Error(), "retry budget") {
		t.Fatalf("err = %v, want a retry-budget explanation", err)
	}
	if got := attempts.Load(); got >= 10 {
		t.Fatalf("attempts = %d; the budget did not stop the retry tail", got)
	}
}
