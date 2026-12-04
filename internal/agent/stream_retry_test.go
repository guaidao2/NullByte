package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
)

// countingExecutor records how many times the runner actually executes a tool.
// The stream retry inside the llm adapter must never cause a duplicate.
type countingExecutor struct {
	mu    sync.Mutex
	calls int
}

func (e *countingExecutor) Specs() []llm.ToolSpec {
	return []llm.ToolSpec{{Name: "echo", Description: "echo", Parameters: json.RawMessage(`{"type":"object"}`)}}
}

func (e *countingExecutor) Execute(context.Context, llm.ToolCall) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	return "ok", nil
}

func (e *countingExecutor) Calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func TestRunnerExecutesToolOnceAfterStreamRetry(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flush := func() {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		send := func(chunk string) {
			fmt.Fprintf(w, "data: %s\n\n", chunk)
			flush()
		}
		flush()
		switch requests.Add(1) {
		case 1:
			// A complete tool call, then the transport stalls before [DONE].
			send(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"stale-1","function":{"name":"echo","arguments":"{\"n\":1}"}}]},"finish_reason":"tool_calls"}]}`)
			<-r.Context().Done()
		case 2:
			send(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"fresh-1","function":{"name":"echo","arguments":"{\"n\":2}"}}]},"finish_reason":"tool_calls"}]}`)
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			send(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`)
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	defer srv.Close()

	provider, err := llm.New(llm.Config{
		Kind: "openai", BaseURL: srv.URL, Model: "m",
		Stream: llm.StreamConfig{IdleTimeout: 80 * time.Millisecond, MaxRetries: 1},
	}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	exec := &countingExecutor{}
	r := &Runner{Provider: provider, Model: "m", Executor: exec, MaxIterations: 0}
	res, err := r.Run(context.Background(), TurnRequest{
		Messages: []llm.Message{{Role: "user", Content: "go"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := exec.Calls(); got != 1 {
		t.Fatalf("tool executions = %d, want exactly 1 despite the retried stream", got)
	}
	if res.ToolCalls != 1 || res.StopReason != "final" || res.Content != "done" {
		t.Fatalf("result = %+v", res)
	}
	if got := requests.Load(); got != 3 {
		t.Fatalf("server requests = %d, want 3 (stall, retried tool call, final answer)", got)
	}
}
