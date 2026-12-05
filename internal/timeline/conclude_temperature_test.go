package timeline

import (
	"context"
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
)

type temperatureProvider struct {
	fakeProvider
	temperature float64
	set         bool
}

func (p *temperatureProvider) Temperature() float64 { return p.temperature }
func (p *temperatureProvider) TemperatureSet() bool { return p.set }

func concludeInput() WorkerInput {
	return WorkerInput{
		Goal:       Goal{Description: "ship it"},
		Assignment: Assignment{ID: "asg-temp", RunID: "run-temp", Target: "t", Objective: "o"},
	}
}

func TestConcludeSendsExplicitZeroTemperature(t *testing.T) {
	provider := &temperatureProvider{
		fakeProvider: fakeProvider{responses: []llm.Response{{Content: `{"note":"concluded","done":false}`}}},
		temperature:  0,
		set:          true,
	}
	worker := &AgentWorker{Provider: provider, Model: "m", Config: config.Config{}}
	if _, err := worker.Conclude(context.Background(), concludeInput(), "failed"); err != nil {
		t.Fatal(err)
	}
	if len(provider.requests) == 0 {
		t.Fatal("conclude made no request")
	}
	req := provider.requests[len(provider.requests)-1]
	if !req.TemperatureSet || req.Temperature != 0 {
		t.Fatalf("conclude request temperature = %v (set=%v), want explicit 0", req.Temperature, req.TemperatureSet)
	}
}

func TestConcludeOmitsUnsetTemperature(t *testing.T) {
	provider := &fakeProvider{responses: []llm.Response{{Content: `{"note":"concluded","done":false}`}}}
	worker := &AgentWorker{Provider: provider, Model: "m", Config: config.Config{}}
	if _, err := worker.Conclude(context.Background(), concludeInput(), "failed"); err != nil {
		t.Fatal(err)
	}
	if len(provider.requests) == 0 {
		t.Fatal("conclude made no request")
	}
	req := provider.requests[len(provider.requests)-1]
	if req.TemperatureSet {
		t.Fatalf("conclude request sent an unset temperature: %+v", req)
	}
}
