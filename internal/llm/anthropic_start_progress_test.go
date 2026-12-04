package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Anthropic's message_start is a parsed protocol frame that proves the
// connection and provider are alive. A slow-thinking model may emit nothing but
// message_start for a long time; that must satisfy the first-token deadline
// (while still not resetting idle, which only real deltas do).
func TestAnthropicMessageStartSatisfiesFirstTokenDeadline(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		sseHeaders(w)
		writeSSE(w, `{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":12}}}`)
		time.Sleep(140 * time.Millisecond)
		writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"late but alive"}}`)
		writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
	}))
	defer srv.Close()

	p := NewAnthropic(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{
			FirstTokenTimeout: 60 * time.Millisecond,
			IdleTimeout:       time.Second,
			MaxRetries:        2,
		},
	}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "think slowly"}},
	}, func(string) {})
	if err != nil {
		t.Fatalf("message_start was not counted as first-token progress: %v", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
	if resp.Content != "late but alive" {
		t.Fatalf("content = %q", resp.Content)
	}
}

// A content_block_start for a thinking block is also a liveness frame.
func TestAnthropicThinkingBlockStartSatisfiesFirstTokenDeadline(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		sseHeaders(w)
		writeSSE(w, `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
		time.Sleep(120 * time.Millisecond)
		writeSSE(w, `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`)
		writeSSE(w, `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"done"}}`)
		writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
	}))
	defer srv.Close()

	p := NewAnthropic(Config{
		BaseURL: srv.URL, Model: "m",
		Stream: StreamConfig{FirstTokenTimeout: 60 * time.Millisecond, IdleTimeout: time.Second, MaxRetries: 2},
	}, srv.Client())
	resp, err := p.ChatStream(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "think"}},
	}, func(string) {})
	if err != nil {
		t.Fatalf("thinking block start was not counted as progress: %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1", attempts.Load())
	}
	if resp.Content != "done" {
		t.Fatalf("content = %q", resp.Content)
	}
}
