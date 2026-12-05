package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultUsesWorkingDirectory(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cfg := Default()
	if cfg.DataDir != filepath.Join(cwd, "data") {
		t.Fatalf("DataDir = %q", cfg.DataDir)
	}
	if cfg.Workspace != filepath.Join(cwd, "workspace") {
		t.Fatalf("Workspace = %q", cfg.Workspace)
	}
	if len(cfg.Skills) != 1 || cfg.Skills[0] != filepath.Join(cwd, "skills") {
		t.Fatalf("Skills = %v", cfg.Skills)
	}
	t.Setenv("NULLBYTE_CONFIG", "")
	if got := Path(); got != filepath.Join(cwd, "config.json") {
		t.Fatalf("Path = %q", got)
	}
}

func TestLoadDropsLegacyApprovalSection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	legacy := `{"version":3,"approval":{"mode":"ask","askTools":["shell"]}}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NULLBYTE_CONFIG", path)
	t.Setenv("NULLBYTE_DATA_DIR", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != SchemaVersion {
		t.Fatalf("version = %d, want %d", cfg.Version, SchemaVersion)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "approval") {
		t.Fatalf("legacy approval section survived a rewrite: %s", saved)
	}
}

func TestModelTokenDefaults(t *testing.T) {
	cfg := Default()
	if cfg.Runtime.MaxOutputTokens != 32768 {
		t.Fatalf("MaxOutputTokens = %d, want 32768", cfg.Runtime.MaxOutputTokens)
	}
	if cfg.Runtime.ContextWindow != 1000000 {
		t.Fatalf("ContextWindow = %d, want 1000000", cfg.Runtime.ContextWindow)
	}
	cfg.Providers = []Provider{{Kind: "openai", MaxTokens: 0, MaxTokensField: "MAX_COMPLETION_TOKENS"}}
	normalize(&cfg)
	if cfg.Providers[0].MaxTokens != 0 {
		t.Fatalf("provider MaxTokens = %d, want 0 (inherit runtime)", cfg.Providers[0].MaxTokens)
	}
	if cfg.Providers[0].MaxTokensField != "max_completion_tokens" {
		t.Fatalf("provider MaxTokensField = %q", cfg.Providers[0].MaxTokensField)
	}
}

func TestLegacyTokenDefaultsUpgrade(t *testing.T) {
	cfg := Default()
	cfg.Runtime.MaxOutputTokens = 8192
	cfg.Runtime.ContextWindow = 128000
	cfg.Providers = []Provider{{MaxTokens: 4096}}
	upgradeLegacyDefaults(&cfg)
	if cfg.Runtime.MaxOutputTokens != 32768 || cfg.Runtime.ContextWindow != 1000000 {
		t.Fatalf("runtime upgrade = %+v", cfg.Runtime)
	}
	if cfg.Providers[0].MaxTokens != 32768 {
		t.Fatalf("provider upgrade = %d", cfg.Providers[0].MaxTokens)
	}
}

func TestLoadUpgradesLegacyConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	legacy := `{
  "providers": [{"id":"p1","kind":"openai","maxTokens":4096}],
  "runtime": {"maxOutputTokens":8192,"contextWindow":128000}
}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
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
	if cfg.Runtime.MaxOutputTokens != 32768 || cfg.Runtime.ContextWindow != 1000000 {
		t.Fatalf("runtime = %+v", cfg.Runtime)
	}
	if len(cfg.Providers) != 1 || cfg.Providers[0].MaxTokens != 32768 {
		t.Fatalf("providers = %+v", cfg.Providers)
	}
}

func TestLoadMigratesLegacyBudgets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	legacy := `{
  "version": 2,
  "runtime": {"maxIterations": 60, "maxAutoTurns": 40}
}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NULLBYTE_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.MaxIterations != 0 || cfg.Runtime.MaxAutoTurns != 0 {
		t.Fatalf("legacy budgets were not removed: %+v", cfg.Runtime)
	}
}

func TestLoadKeepsExplicitBudgets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	explicit := `{
  "version": 3,
  "runtime": {"maxIterations": 60, "maxAutoTurns": 40}
}`
	if err := os.WriteFile(path, []byte(explicit), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NULLBYTE_CONFIG", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.MaxIterations != 60 || cfg.Runtime.MaxAutoTurns != 40 {
		t.Fatalf("explicit budgets were changed: %+v", cfg.Runtime)
	}
}
