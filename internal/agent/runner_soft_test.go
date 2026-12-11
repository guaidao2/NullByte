package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
)

type softProvider struct {
	mu        sync.Mutex
	responses []llm.Response
	requests  []llm.Request
}

func (p *softProvider) ID() string { return "soft" }
func (p *softProvider) Chat(_ context.Context, req llm.Request) (llm.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	index := len(p.requests) - 1
	if index >= len(p.responses) {
		return llm.Response{Content: "final"}, nil
	}
	return p.responses[index], nil
}

type slowShellExecutor struct {
	mu    sync.Mutex
	calls int
}

func (e *slowShellExecutor) Specs() []llm.ToolSpec {
	return []llm.ToolSpec{{Name: "shell", Description: "shell", Parameters: json.RawMessage(`{"type":"object"}`)}}
}

func (e *slowShellExecutor) Execute(_ context.Context, _ llm.ToolCall) (string, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	time.Sleep(150 * time.Millisecond)
	return "shell-output-done", nil
}

// A shell call already in flight when the soft deadline passes must finish and
// keep its output; the next shell call is rejected and task_result remains.
func TestRunnerSoftDeadlineDoesNotCancelInflightTool(t *testing.T) {
	provider := &softProvider{responses: []llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "shell", Arguments: json.RawMessage(`{}`)}}},
		{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "shell", Arguments: json.RawMessage(`{}`)}}},
		{Content: "final"},
	}}
	executor := &slowShellExecutor{}
	runner := &Runner{
		Provider: provider, Executor: executor, MaxIterations: 5,
		SoftDeadline:       time.Now().Add(50 * time.Millisecond),
		WrapUpMessage:      "soft deadline wrap-up",
		WrapUpAllowedTools: []string{"task_result"},
	}
	result, err := runner.Run(context.Background(), TurnRequest{
		Messages: []llm.Message{{Role: "user", Content: "work"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Content != "final" {
		t.Fatalf("final content = %q", result.Content)
	}
	if executor.calls != 1 {
		t.Fatalf("shell executions = %d, want only the in-flight one", executor.calls)
	}
	if len(provider.requests) < 3 {
		t.Fatalf("requests = %d", len(provider.requests))
	}
	var sawDone, sawRejected, sawWrap bool
	for _, req := range provider.requests[1:] {
		for _, msg := range req.Messages {
			if msg.Role == "tool" {
				if strings.Contains(msg.Content, "shell-output-done") {
					sawDone = true
				}
				if strings.Contains(msg.Content, "rejected: time budget") {
					sawRejected = true
				}
			}
			if msg.Role == "user" && strings.Contains(msg.Content, "soft deadline wrap-up") {
				sawWrap = true
			}
		}
	}
	if !sawDone || !sawRejected || !sawWrap {
		t.Fatalf("done=%v rejected=%v wrap=%v", sawDone, sawRejected, sawWrap)
	}
}
