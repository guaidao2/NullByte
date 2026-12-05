package timeline

import (
	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
)

// effectiveAgentSettings is the one place planner and worker resolve their
// model budget. It reads the provider's own context/max-tokens/temperature when
// the adapter exposes them (real providers do), then delegates the single
// provider > runtime > default resolution to config.
func effectiveAgentSettings(provider llm.Provider, runtime config.RuntimeConfig) config.AgentSettings {
	var channel config.Provider
	if provider != nil {
		if values, ok := provider.(interface{ ContextWindow() int }); ok {
			channel.ContextWindow = values.ContextWindow()
		}
		if values, ok := provider.(interface{ OutputCap() int }); ok {
			channel.MaxTokens = values.OutputCap()
		}
		if values, ok := provider.(interface{ Temperature() float64 }); ok {
			channel.Temperature = values.Temperature()
		}
		if values, ok := provider.(interface{ TemperatureSet() bool }); ok {
			channel.TemperatureSet = values.TemperatureSet()
		}
	}
	return config.EffectiveAgentSettings(channel, runtime)
}

// settings is the planner's resolved model budget.
func (p *LLMPlanner) settings() config.AgentSettings {
	if p == nil {
		return config.EffectiveAgentSettings(config.Provider{}, config.RuntimeConfig{})
	}
	return effectiveAgentSettings(p.Provider, p.Runtime)
}

// settings is the worker's resolved model budget. It is the same resolver the
// planner uses, so the two paths cannot disagree.
func (w *AgentWorker) settings() config.AgentSettings {
	if w == nil {
		return config.EffectiveAgentSettings(config.Provider{}, config.RuntimeConfig{})
	}
	return effectiveAgentSettings(w.Provider, w.Config.Runtime)
}
