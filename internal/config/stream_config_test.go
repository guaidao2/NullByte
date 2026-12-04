package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultStreamStabilitySettings(t *testing.T) {
	cfg := Default()
	if cfg.Runtime.StreamFirstTokenSeconds != 60 {
		t.Fatalf("streamFirstTokenSeconds = %d, want 60", cfg.Runtime.StreamFirstTokenSeconds)
	}
	if cfg.Runtime.StreamIdleSeconds != 90 {
		t.Fatalf("streamIdleSeconds = %d, want 90", cfg.Runtime.StreamIdleSeconds)
	}
	if cfg.Runtime.StreamMaxRetries != 3 {
		t.Fatalf("streamMaxRetries = %d, want 3", cfg.Runtime.StreamMaxRetries)
	}
	if cfg.Runtime.StreamRetryBudgetSeconds != 900 {
		t.Fatalf("streamRetryBudgetSeconds = %d, want 900", cfg.Runtime.StreamRetryBudgetSeconds)
	}
	if cfg.Runtime.StreamAttemptMaxSeconds != 300 {
		t.Fatalf("streamAttemptMaxSeconds = %d, want 300", cfg.Runtime.StreamAttemptMaxSeconds)
	}
	// The attempt cap must leave room for a retry: a full capped attempt plus
	// its backoff has to fit inside the retry budget.
	if cfg.Runtime.StreamAttemptMaxSeconds >= cfg.Runtime.StreamRetryBudgetSeconds {
		t.Fatalf("attempt cap %d does not fit in retry budget %d",
			cfg.Runtime.StreamAttemptMaxSeconds, cfg.Runtime.StreamRetryBudgetSeconds)
	}
}

func TestValidateRejectsNegativeStreamSettings(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"streamFirstTokenSeconds", func(c *Config) { c.Runtime.StreamFirstTokenSeconds = -1 }},
		{"streamIdleSeconds", func(c *Config) { c.Runtime.StreamIdleSeconds = -1 }},
		{"streamMaxRetries", func(c *Config) { c.Runtime.StreamMaxRetries = -1 }},
		{"streamRetryBudgetSeconds", func(c *Config) { c.Runtime.StreamRetryBudgetSeconds = -1 }},
	}
	for _, tc := range cases {
		cfg := Default()
		tc.mutate(&cfg)
		err := Validate(cfg)
		if err == nil || !strings.Contains(err.Error(), tc.name) {
			t.Fatalf("%s: validate = %v", tc.name, err)
		}
	}
}

func TestLoadMigratesLegacyStreamDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	// A schema-3 file has no stream fields at all.
	if err := os.WriteFile(path, []byte(`{"version":3,"runtime":{"maxIterations":60}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NULLBYTE_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != SchemaVersion {
		t.Fatalf("version = %d, want %d", cfg.Version, SchemaVersion)
	}
	if cfg.Runtime.StreamFirstTokenSeconds != 60 || cfg.Runtime.StreamIdleSeconds != 90 || cfg.Runtime.StreamMaxRetries != 3 ||
		cfg.Runtime.StreamRetryBudgetSeconds != 900 || cfg.Runtime.StreamAttemptMaxSeconds != 300 {
		t.Fatalf("stream defaults not migrated: %+v", cfg.Runtime)
	}
	// The schema bump must not rewrite a v3 user's explicit loop settings.
	if cfg.Runtime.MaxIterations != 60 {
		t.Fatalf("explicit maxIterations was rewritten: %+v", cfg.Runtime)
	}
}

func TestLoadKeepsExplicitZeroStreamSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	explicit := `{
  "version": 4,
  "runtime": {"streamFirstTokenSeconds": 0, "streamIdleSeconds": 0, "streamMaxRetries": 0,
              "streamRetryBudgetSeconds": 0, "streamAttemptMaxSeconds": 0}
}`
	if err := os.WriteFile(path, []byte(explicit), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NULLBYTE_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.StreamFirstTokenSeconds != 0 || cfg.Runtime.StreamIdleSeconds != 0 || cfg.Runtime.StreamMaxRetries != 0 ||
		cfg.Runtime.StreamRetryBudgetSeconds != 0 || cfg.Runtime.StreamAttemptMaxSeconds != 0 {
		t.Fatalf("explicit zero (disabled) settings were overwritten: %+v", cfg.Runtime)
	}
}

// A schema-4 file still carries the old 600/240 pair. The v5 upgrade must
// replace exactly that self-contradictory default while keeping a custom pair.
func TestLoadUpgradesLegacyStreamTimeoutDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	legacy := `{"version":4,"runtime":{"streamRetryBudgetSeconds":240,"streamAttemptMaxSeconds":600}}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NULLBYTE_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.StreamRetryBudgetSeconds != 900 || cfg.Runtime.StreamAttemptMaxSeconds != 300 {
		t.Fatalf("legacy stream timeouts not upgraded: %+v", cfg.Runtime)
	}

	custom := filepath.Join(dir, "custom.json")
	if err := os.WriteFile(custom, []byte(`{"version":4,"runtime":{"streamRetryBudgetSeconds":700,"streamAttemptMaxSeconds":500}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NULLBYTE_CONFIG", custom)
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.StreamRetryBudgetSeconds != 700 || cfg.Runtime.StreamAttemptMaxSeconds != 500 {
		t.Fatalf("custom stream timeouts were rewritten: %+v", cfg.Runtime)
	}
}

func TestValidateRejectsOversizedStreamTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
	}{
		{"streamRetryBudgetSeconds", func(c *Config) { c.Runtime.StreamRetryBudgetSeconds = 99999 }},
		{"streamAttemptMaxSeconds", func(c *Config) { c.Runtime.StreamAttemptMaxSeconds = 99999 }},
	} {
		cfg := Default()
		tc.mutate(&cfg)
		err := Validate(cfg)
		if err == nil || !strings.Contains(err.Error(), tc.name) {
			t.Fatalf("%s: validate = %v", tc.name, err)
		}
	}
}
