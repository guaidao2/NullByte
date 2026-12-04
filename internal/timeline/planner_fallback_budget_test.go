package timeline

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
)

// When the planner's read window closes it falls back to one single-shot call.
// That call must use the same streaming transport policy as every other model
// call, including the retry budget, instead of the legacy Chat path's
// 10 x 300s / 50-minute retry tail.
func TestPlannerFallbackUsesStreamRetryBudget(t *testing.T) {
	tl, runID, goal := seedToolRun(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	provider := llm.NewOpenAI(llm.Config{
		BaseURL: srv.URL, Model: "m",
		Stream: llm.StreamConfig{
			FirstTokenTimeout: time.Second,
			MaxRetries:        5,
			RetryBudget:       40 * time.Millisecond,
		},
	}, srv.Client())
	planner := &LLMPlanner{
		Provider: provider, Model: "m", MaxTokens: 2000,
		Store: tl, ReadBudget: time.Nanosecond,
	}
	_, err := planner.Plan(context.Background(), PlanInput{RunID: runID, Goal: goal})
	if err == nil {
		t.Fatal("both the read loop and the fallback should fail here")
	}
	if got := attempts.Load(); got == 0 {
		t.Fatal("fallback never reached the provider")
	} else if got >= 10 {
		t.Fatalf("fallback used the legacy 10-attempt Chat path (%d attempts)", got)
	}
	if !strings.Contains(err.Error(), "stream retry budget") {
		t.Fatalf("fallback error = %v; want the streaming retry-budget explanation", err)
	}
	if strings.Contains(err.Error(), "llm retry exhausted") {
		t.Fatalf("fallback used the legacy doWithRetry path: %v", err)
	}
}
