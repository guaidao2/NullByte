package config

import (
	"strings"
	"testing"
)

func TestValidateRejectsNegativeTimelineBudgets(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"soft", func(c *Config) { c.Runtime.TimelineAssignmentSoftSeconds = -1 }},
		{"hard", func(c *Config) { c.Runtime.TimelineAssignmentHardSeconds = -1 }},
		{"wall", func(c *Config) { c.Runtime.TimelineRunWallSeconds = -1 }},
		{"bootstrap", func(c *Config) { c.Runtime.TimelineBootstrapSeconds = -1 }},
		{"plannerread", func(c *Config) { c.Runtime.PlannerReadSeconds = -1 }},
	}
	for _, tc := range cases {
		cfg := Default()
		tc.mutate(&cfg)
		err := Validate(cfg)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.name) {
			t.Fatalf("%s: validate = %v", tc.name, err)
		}
	}
	cfg := Default()
	cfg.Runtime.TimelineAssignmentSoftSeconds = 0
	cfg.Runtime.TimelineAssignmentHardSeconds = 0
	cfg.Runtime.TimelineRunWallSeconds = 0
	cfg.Runtime.TimelineBootstrapSeconds = 0
	cfg.Runtime.PlannerReadSeconds = 0
	if err := Validate(cfg); err != nil {
		t.Fatalf("zero budgets should be valid: %v", err)
	}
}

func TestDefaultPlannerReadBudget(t *testing.T) {
	cfg := Default()
	if cfg.Runtime.PlannerReadSeconds != 120 {
		t.Fatalf("planner read seconds = %d, want 120", cfg.Runtime.PlannerReadSeconds)
	}
}

func TestDefaultBootstrapBudgetIsFiveMinutes(t *testing.T) {
	cfg := Default()
	if cfg.Runtime.TimelineBootstrapSeconds != 300 {
		t.Fatalf("bootstrap seconds = %d, want 300", cfg.Runtime.TimelineBootstrapSeconds)
	}
	if cfg.Runtime.TimelineAssignmentHardSeconds != 0 {
		t.Fatalf("hard timeout default = %d, want 0 (no hidden 30-minute cap)", cfg.Runtime.TimelineAssignmentHardSeconds)
	}
}
