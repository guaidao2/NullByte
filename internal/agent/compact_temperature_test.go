package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/llm"
)

type temperatureProvider struct {
	requests []llm.Request
}

func (p *temperatureProvider) ID() string { return "temp" }

func (p *temperatureProvider) Chat(_ context.Context, req llm.Request) (llm.Response, error) {
	p.requests = append(p.requests, req)
	return llm.Response{Content: "summary"}, nil
}

func longHistory() []llm.Message {
	messages := []llm.Message{}
	for i := 0; i < 20; i++ {
		messages = append(messages, llm.Message{Role: "user", Content: strings.Repeat("x", 4000)})
	}
	return messages
}

func TestCompactionRequestCarriesExplicitZeroTemperature(t *testing.T) {
	provider := &temperatureProvider{}
	_, changed := compactMessagesWithArchive(context.Background(), provider, "m", longHistory(), 1000, 4, false, nil, "", 0, true)
	if !changed {
		t.Fatal("expected compaction")
	}
	if len(provider.requests) == 0 {
		t.Fatal("compaction made no model request")
	}
	last := provider.requests[len(provider.requests)-1]
	if !last.TemperatureSet || last.Temperature != 0 {
		t.Fatalf("compaction request temperature = %v (set=%v), want explicit 0", last.Temperature, last.TemperatureSet)
	}
}

func TestCompactionRequestCarriesTemperature(t *testing.T) {
	provider := &temperatureProvider{}
	if _, changed := compactMessagesWithArchive(context.Background(), provider, "m", longHistory(), 1000, 4, false, nil, "", 0.7, true); !changed {
		t.Fatal("expected compaction")
	}
	if len(provider.requests) == 0 {
		t.Fatal("compaction made no model request")
	}
	last := provider.requests[len(provider.requests)-1]
	if !last.TemperatureSet || last.Temperature != 0.7 {
		t.Fatalf("compaction request temperature = %v (set=%v), want 0.7", last.Temperature, last.TemperatureSet)
	}
}
