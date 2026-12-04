package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/llm"
)

type compactProvider struct {
	requests []llm.Request
}

func (p *compactProvider) ID() string { return "compact" }

func (p *compactProvider) Chat(_ context.Context, req llm.Request) (llm.Response, error) {
	p.requests = append(p.requests, req)
	if len(p.requests) == 1 {
		return llm.Response{Content: "older work summary"}, nil
	}
	return llm.Response{Content: "done"}, nil
}

func TestRunnerCompactsBeforeModelCall(t *testing.T) {
	provider := &compactProvider{}
	runner := &Runner{Provider: provider, Model: "m", ContextWindow: 100, CompactKeep: 2}
	msgs := make([]llm.Message, 0, 10)
	for i := 0; i < 10; i++ {
		msgs = append(msgs, llm.Message{Role: "user", Content: strings.Repeat("x", 100)})
	}
	result, err := runner.Run(context.Background(), TurnRequest{
		System: "system", Messages: msgs, MaxTokens: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Content != "done" {
		t.Fatalf("content = %q", result.Content)
	}
	if len(provider.requests) < 2 {
		t.Fatalf("requests = %d, want summary + model call", len(provider.requests))
	}
	last := provider.requests[len(provider.requests)-1]
	found := false
	for _, message := range last.Messages {
		if strings.Contains(message.Content, "较早历史摘要") {
			found = true
		}
	}
	if !found {
		t.Fatalf("compacted summary missing from model request: %+v", last.Messages)
	}
}
