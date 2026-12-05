package config

import (
	"os"
	"strings"
	"testing"
)

func TestEffectiveAgentSettingsPriorityAndDefaults(t *testing.T) {
	runtime := RuntimeConfig{ContextWindow: 128000, MaxOutputTokens: 8192}
	provider := Provider{ContextWindow: 1_000_000, MaxTokens: 64000, Temperature: 0.7}
	got := EffectiveAgentSettings(provider, runtime)
	if got.ContextWindow != 1_000_000 {
		t.Fatalf("contextWindow = %d, want 1000000 (1M must not be clamped)", got.ContextWindow)
	}
	if got.MaxTokens != 64000 || got.Temperature != 0.7 {
		t.Fatalf("settings = %+v", got)
	}
	fallback := EffectiveAgentSettings(Provider{}, runtime)
	if fallback.ContextWindow != 128000 || fallback.MaxTokens != 8192 {
		t.Fatalf("runtime fallback = %+v", fallback)
	}
	defaults := EffectiveAgentSettings(Provider{}, RuntimeConfig{})
	if defaults.ContextWindow != 1_000_000 || defaults.MaxTokens != 32768 {
		t.Fatalf("defaults = %+v", defaults)
	}
}

func TestEffectiveAgentSettingsTemperatureSet(t *testing.T) {
	explicitZero := EffectiveAgentSettings(Provider{Temperature: 0, TemperatureSet: true}, RuntimeConfig{})
	if !explicitZero.TemperatureSet || explicitZero.Temperature != 0 {
		t.Fatalf("explicit zero temperature = %+v", explicitZero)
	}
	unset := EffectiveAgentSettings(Provider{}, RuntimeConfig{})
	if unset.TemperatureSet {
		t.Fatalf("unset temperature reported as set: %+v", unset)
	}
	nonzero := EffectiveAgentSettings(Provider{Temperature: 0.4}, RuntimeConfig{})
	if !nonzero.TemperatureSet || nonzero.Temperature != 0.4 {
		t.Fatalf("nonzero temperature = %+v", nonzero)
	}
}

func TestValidateModelLimits(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Provider)
		want   string
	}{
		{"negative context", func(p *Provider) { p.ContextWindow = -1 }, "contextWindow"},
		{"small context", func(p *Provider) { p.ContextWindow = 1024 }, "contextWindow"},
		{"huge context", func(p *Provider) { p.ContextWindow = 1_000_001 }, "contextWindow"},
		{"negative max tokens", func(p *Provider) { p.MaxTokens = -1 }, "maxTokens"},
		{"small max tokens", func(p *Provider) { p.MaxTokens = 100 }, "maxTokens"},
		{"huge max tokens", func(p *Provider) { p.MaxTokens = 200_001 }, "maxTokens"},
		{"negative temperature", func(p *Provider) { p.Temperature = -0.1 }, "temperature"},
		{"too hot", func(p *Provider) { p.Temperature = 2.1 }, "temperature"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			cfg.Providers = []Provider{{ID: "p1", Kind: "openai", Model: "m"}}
			tc.mutate(&cfg.Providers[0])
			err := Validate(cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error = %v, want mention of %s", err, tc.want)
			}
		})
	}
	valid := Default()
	valid.Providers = []Provider{{ID: "p1", Kind: "openai", Model: "m", ContextWindow: 4096, MaxTokens: 256, Temperature: 2}}
	if err := Validate(valid); err != nil {
		t.Fatalf("valid settings rejected: %v", err)
	}
}

func TestLoadRejectsInvalidModelSettings(t *testing.T) {
	for name, provider := range map[string]string{
		"small context":   `{"id":"p1","kind":"openai","model":"m","contextWindow":1024}`,
		"huge context":    `{"id":"p1","kind":"openai","model":"m","contextWindow":1000001}`,
		"small maxTokens": `{"id":"p1","kind":"openai","model":"m","maxTokens":100}`,
		"hot temperature": `{"id":"p1","kind":"openai","model":"m","temperature":2.5}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := dir + "/config.json"
			body := `{"version":5,"providers":[` + provider + `]}`
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("NULLBYTE_CONFIG", path)
			if _, err := Load(); err == nil {
				t.Fatal("Load accepted invalid model settings")
			}
		})
	}
}

func TestLoadRejectsNegativeRuntimeWindow(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/config.json"
	body := `{"version":5,"runtime":{"contextWindow":-1}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NULLBYTE_CONFIG", path)
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted a negative runtime.contextWindow")
	}
}

func TestValidateRuntimeFallbackLimits(t *testing.T) {
	cfg := Default()
	cfg.Runtime.ContextWindow = 100
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "runtime.contextWindow") {
		t.Fatalf("runtime contextWindow error = %v", err)
	}
	cfg = Default()
	cfg.Runtime.MaxOutputTokens = 100
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "runtime.maxOutputTokens") {
		t.Fatalf("runtime maxOutputTokens error = %v", err)
	}
}
