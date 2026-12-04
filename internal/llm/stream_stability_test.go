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

// stallUntilCanceled writes and flushes whatever the caller already wrote, then
// blocks until the client abandons the request. It simulates a transport that
// keeps the connection open without ever sending another byte.
func stallUntilCanceled(r *http.Request) {
	<-r.Context().Done()
}

func sseHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func writeSSE(w http.ResponseWriter, chunk string) {
	fmt.Fprintf(w, "data: %s\n\n", chunk)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func TestStreamFirstTokenTimeoutRetries(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch attempts.Add(1) {
		case 1:
			// Headers only: no content/reasoning/tool delta ever arrives.
			sseHeaders(w)
			stallUntilCanceled(r)
		default:
			sseHeaders(w)
			writeSSE(w, `{"choices":[{"delta":{"content":"Hello"}}]}`)
			writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{FirstTokenTimeout: 80 * time.Millisecond, MaxRetries: 1},
	}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	if resp.Content != "Hello" {
		t.Fatalf("content = %q", resp.Content)
	}
}

func TestStreamIdleTimeoutRetries(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch attempts.Add(1) {
		case 1:
			sseHeaders(w)
			writeSSE(w, `{"choices":[{"delta":{"content":"partial"}}]}`)
			stallUntilCanceled(r)
		default:
			sseHeaders(w)
			writeSSE(w, `{"choices":[{"delta":{"content":"Hello"}}]}`)
			writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{IdleTimeout: 80 * time.Millisecond, MaxRetries: 1},
	}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	// The half-finished first attempt must be discarded, not concatenated.
	if resp.Content != "Hello" {
		t.Fatalf("content = %q, want only the retried response", resp.Content)
	}
	if len(resp.ToolCalls) != 0 {
		t.Fatalf("tool calls = %+v", resp.ToolCalls)
	}
}

func TestStreamPartialToolCallIsDiscarded(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch attempts.Add(1) {
		case 1:
			sseHeaders(w)
			writeSSE(w, `{"choices":[{"delta":{"content":"partial"}}]}`)
			writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"stale-1","function":{"name":"shell","arguments":"{\"command\":\"id\"}"}}]},"finish_reason":"tool_calls"}]}`)
			// The tool call arrived complete, but the stream never finishes.
			stallUntilCanceled(r)
		default:
			sseHeaders(w)
			writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"fresh-1","function":{"name":"shell","arguments":"{\"command\":\"whoami\"}"}}]},"finish_reason":"tool_calls"}]}`)
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{IdleTimeout: 80 * time.Millisecond, MaxRetries: 1},
	}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	if resp.Content != "" {
		t.Fatalf("content = %q, want the stale attempt discarded", resp.Content)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "fresh-1" {
		t.Fatalf("tool calls = %+v, want only the retried call", resp.ToolCalls)
	}
}

func TestStreamBadRequestIsNotRetried(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"message":"bad request"}}`)
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{FirstTokenTimeout: 80 * time.Millisecond, MaxRetries: 3},
	}, srv.Client())
	_, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {})
	if err == nil {
		t.Fatal("expected a 400 error")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 (4xx must not be retried)", got)
	}
	if !strings.Contains(err.Error(), "400") {
		t.Fatalf("error = %v", err)
	}
}

func TestStreamZeroConfigDisablesDeadlinesAndRetries(t *testing.T) {
	// With no configured deadlines a slow first token must still succeed.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseHeaders(w)
		time.Sleep(120 * time.Millisecond)
		writeSSE(w, `{"choices":[{"delta":{"content":"slow but fine"}}]}`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAI(Config{BaseURL: srv.URL, Model: "m"}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "slow but fine" {
		t.Fatalf("content = %q", resp.Content)
	}

	// Zero retries means a retryable status fails after exactly one attempt.
	var attempts atomic.Int32
	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer fail.Close()
	p = NewOpenAI(Config{BaseURL: fail.URL, Model: "m"}, fail.Client())
	if _, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {}); err == nil {
		t.Fatal("expected a 503 error")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 with MaxRetries=0", got)
	}
}

func TestStreamStopsWhenParentContextCanceled(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		sseHeaders(w)
		stallUntilCanceled(r)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{FirstTokenTimeout: time.Second, MaxRetries: 3},
	}, srv.Client())
	started := time.Now()
	if _, err := p.ChatStream(ctx, Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {}); err == nil {
		t.Fatal("expected parent cancellation")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 (no retry after cancellation)", got)
	}
	if time.Since(started) > time.Second {
		t.Fatalf("cancellation took %s", time.Since(started))
	}
}

func TestAnthropicStreamFirstTokenTimeoutRetries(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseHeaders(w)
		if attempts.Add(1) == 1 {
			// Thinking-only headers are still just the response; no delta.
			stallUntilCanceled(r)
			return
		}
		writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}`)
		writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
	}))
	defer srv.Close()

	p := NewAnthropic(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{FirstTokenTimeout: 80 * time.Millisecond, MaxRetries: 1},
	}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	if resp.Content != "Hi" {
		t.Fatalf("content = %q", resp.Content)
	}
}

func TestStreamConfigFromSeconds(t *testing.T) {
	cfg := StreamConfigFromSeconds(60, 90, 3, 900, 300)
	if cfg.FirstTokenTimeout != time.Minute || cfg.IdleTimeout != 90*time.Second || cfg.MaxRetries != 3 ||
		cfg.RetryBudget != 900*time.Second || cfg.AttemptTimeout != 300*time.Second {
		t.Fatalf("config = %+v", cfg)
	}
	off := StreamConfigFromSeconds(0, 0, 0, 0, 0)
	if off.FirstTokenTimeout != 0 || off.IdleTimeout != 0 || off.MaxRetries != 0 ||
		off.RetryBudget != 0 || off.AttemptTimeout != 0 {
		t.Fatalf("zero config = %+v", off)
	}
	negative := StreamConfigFromSeconds(-1, -1, -2, -1, -1)
	if negative.FirstTokenTimeout != 0 || negative.IdleTimeout != 0 || negative.MaxRetries != 0 ||
		negative.RetryBudget != 0 || negative.AttemptTimeout != 0 {
		t.Fatalf("negative config = %+v", negative)
	}
}

// A 200 SSE stream can carry an error event. It must fail the call instead of
// being treated as a successful empty response.
func TestOpenAIStreamErrorEventFails(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		sseHeaders(w)
		writeSSE(w, `{"error":{"message":"invalid model","type":"invalid_request_error","code":"400"}}`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{FirstTokenTimeout: time.Second, MaxRetries: 2},
	}, srv.Client())
	if _, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {}); err == nil {
		t.Fatal("an SSE error event must fail the call")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d; an invalid_request error is not retryable", got)
	}
}

// Overload/rate-limit error events are transport-transient and follow the same
// retry policy as a 429/503 response.
func TestOpenAIStreamRetryableErrorEventRetries(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch attempts.Add(1) {
		case 1:
			sseHeaders(w)
			writeSSE(w, `{"error":{"message":"upstream overloaded","type":"overloaded_error","code":"529"}}`)
		default:
			sseHeaders(w)
			writeSSE(w, `{"choices":[{"delta":{"content":"ok"}}]}`)
			writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{FirstTokenTimeout: time.Second, MaxRetries: 1},
	}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want retry after overload", got)
	}
	if resp.Content != "ok" {
		t.Fatalf("content = %q", resp.Content)
	}
}

// A role-only first frame proves the stream is alive. A slow-to-think provider
// must not be killed by the first-token deadline just because content has not
// arrived yet.
func TestRoleFrameSatisfiesFirstTokenDeadline(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		sseHeaders(w)
		writeSSE(w, `{"choices":[{"delta":{"role":"assistant"}}]}`)
		time.Sleep(120 * time.Millisecond)
		writeSSE(w, `{"choices":[{"delta":{"content":"late but alive"}}]}`)
		writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		// First token is short; idle is disabled so the 120ms gap itself is fine
		// once the role frame has satisfied the first-token deadline.
		Stream: StreamConfig{FirstTokenTimeout: 50 * time.Millisecond, MaxRetries: 2},
	}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {})
	if err != nil {
		t.Fatalf("role frame was not counted as first-token progress: %v", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
	if resp.Content != "late but alive" {
		t.Fatalf("content = %q", resp.Content)
	}
}

// The cumulative retry budget caps the whole logical call even when every
// attempt is short and retryable.
func TestStreamRetryBudgetStopsAttempts(t *testing.T) {
	fastRetry(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{
			FirstTokenTimeout: time.Second,
			MaxRetries:        10,
			RetryBudget:       30 * time.Millisecond,
		},
	}, srv.Client())
	_, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {})
	if err == nil {
		t.Fatal("exhausted retry budget must return an error")
	}
	if !strings.Contains(err.Error(), "retry budget") {
		t.Fatalf("err = %v, want a retry-budget explanation", err)
	}
	if got := attempts.Load(); got >= 11 {
		t.Fatalf("attempts = %d; cumulative budget did not stop the loop", got)
	}
}

// With both the first-token and idle watchdogs disabled, the per-attempt cap
// is the only upper bound: a server that accepts the request and sends nothing
// must not hang the call forever.
func TestStreamAttemptTimeoutBoundsSilentStreamWithWatchdogsOff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseHeaders(w)
		stallUntilCanceled(r)
	}))
	defer srv.Close()

	p := NewOpenAI(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{MaxRetries: 0, AttemptTimeout: 120 * time.Millisecond},
	}, srv.Client())
	started := time.Now()
	_, err := p.ChatStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(string) {})
	if err == nil {
		t.Fatal("a silent attempt must time out even with both watchdogs disabled")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("attempt cap did not fire promptly: %s", elapsed)
	}
	if !strings.Contains(err.Error(), "attempt") {
		t.Fatalf("err = %v, want the attempt-cap explanation", err)
	}
}
