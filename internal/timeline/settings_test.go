package timeline

import (
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
)

// settingsProvider exposes the same optional budget methods as a real adapter.
type settingsProvider struct {
	fakeProvider
	contextWindow int
	maxTokens     int
	temperature   float64
}

func (p *settingsProvider) ContextWindow() int   { return p.contextWindow }
func (p *settingsProvider) OutputCap() int       { return p.maxTokens }
func (p *settingsProvider) Temperature() float64 { return p.temperature }

func TestPlannerAndWorkerShareEffectiveSettings(t *testing.T) {
	provider := &settingsProvider{contextWindow: 1_000_000, maxTokens: 64000, temperature: 0.7}
	runtime := config.RuntimeConfig{ContextWindow: 128000, MaxOutputTokens: 8192}
	planner := &LLMPlanner{Provider: provider, Runtime: runtime}
	worker := &AgentWorker{Provider: provider, Config: config.Config{Runtime: runtime}}
	plannerSettings := planner.settings()
	workerSettings := worker.settings()
	if plannerSettings != workerSettings {
		t.Fatalf("planner/worker settings differ: %+v vs %+v", plannerSettings, workerSettings)
	}
	if plannerSettings.ContextWindow != 1_000_000 {
		t.Fatalf("contextWindow = %d, want 1000000 (1M must not be clamped)", plannerSettings.ContextWindow)
	}
	if plannerSettings.MaxTokens != 64000 || plannerSettings.Temperature != 0.7 {
		t.Fatalf("settings = %+v", plannerSettings)
	}
}

func TestPlannerAndWorkerFallbackToRuntime(t *testing.T) {
	provider := &fakeProvider{}
	runtime := config.RuntimeConfig{ContextWindow: 256000, MaxOutputTokens: 16000}
	planner := &LLMPlanner{Provider: provider, Runtime: runtime}
	worker := &AgentWorker{Provider: provider, Config: config.Config{Runtime: runtime}}
	if got := planner.settings(); got.ContextWindow != 256000 || got.MaxTokens != 16000 {
		t.Fatalf("planner fallback = %+v", got)
	}
	if worker.settings() != planner.settings() {
		t.Fatalf("worker fallback = %+v, planner = %+v", worker.settings(), planner.settings())
	}
}
