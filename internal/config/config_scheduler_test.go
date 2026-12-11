package config

import (
	"testing"
	"time"
)

func TestTimelineSchedulerDefaultsAndClamps(t *testing.T) {
	cfg := Default()
	cfg.Runtime.TimelineWorkers = 0
	cfg.Runtime.TimelineAssignments = 0
	cfg.Runtime.TimelineEvents = 0
	Normalize(&cfg)
	if cfg.Runtime.TimelineWorkers != 3 || cfg.Runtime.TimelineAssignments != 3 || cfg.Runtime.TimelineEvents != 120 {
		t.Fatalf("defaults = %d/%d/%d", cfg.Runtime.TimelineWorkers, cfg.Runtime.TimelineAssignments, cfg.Runtime.TimelineEvents)
	}

	cfg.Runtime.TimelineWorkers = 99
	cfg.Runtime.TimelineAssignments = 99
	cfg.Runtime.TimelineEvents = 9999
	Normalize(&cfg)
	if cfg.Runtime.TimelineWorkers != 32 || cfg.Runtime.TimelineAssignments != 20 || cfg.Runtime.TimelineEvents != 2000 {
		t.Fatalf("clamps = %d/%d/%d", cfg.Runtime.TimelineWorkers, cfg.Runtime.TimelineAssignments, cfg.Runtime.TimelineEvents)
	}
}

// Both hard-timeout fields can be present. AssignmentHard is canonical; the
// deprecated WorkerTimeout is only a fallback, and CLI/server share this method
// so they cannot diverge.
func TestWorkerHardTimeoutPriority(t *testing.T) {
	runtime := RuntimeConfig{}
	if got := runtime.WorkerHardTimeout(); got != 0 {
		t.Fatalf("unset hard timeout = %s, want 0", got)
	}
	runtime.TimelineWorkerTimeoutSeconds = 1800
	if got := runtime.WorkerHardTimeout(); got != 30*time.Minute {
		t.Fatalf("deprecated fallback = %s, want 30m", got)
	}
	runtime.TimelineAssignmentHardSeconds = 300
	if got := runtime.WorkerHardTimeout(); got != 5*time.Minute {
		t.Fatalf("canonical hard timeout = %s, want 5m (must override deprecated field)", got)
	}
}

func TestRuntimeBudgetHelpersMatchCLIContract(t *testing.T) {
	runtime := RuntimeConfig{
		TimelineAssignmentSoftSeconds: 90,
		TimelineBootstrapSeconds:      0,
		PlannerReadSeconds:            120,
	}
	if got := runtime.AssignmentSoftBudget(); got != 90*time.Second {
		t.Fatalf("soft budget = %s", got)
	}
	if got := runtime.BootstrapSoftBudget(); got != 0 {
		t.Fatalf("bootstrap 0 must mean off, got %s", got)
	}
	if got := runtime.PlannerReadBudget(); got != 2*time.Minute {
		t.Fatalf("planner read budget = %s", got)
	}
	if runtime.ExplorationEnabled() {
		t.Fatal("bootstrap 0 must disable initial exploration")
	}
}

func TestConcludeStepsDefaultAndValidation(t *testing.T) {
	cfg := Default()
	if cfg.Runtime.TimelineConcludeSteps != 0 {
		t.Fatalf("conclude steps default = %d, want 0 (unlimited)", cfg.Runtime.TimelineConcludeSteps)
	}
	cfg.Runtime.TimelineConcludeSteps = 200
	if err := Validate(cfg); err != nil {
		t.Fatalf("200 steps rejected: %v", err)
	}
	cfg.Runtime.TimelineConcludeSteps = 201
	if err := Validate(cfg); err != nil {
		t.Fatalf("201 steps must be accepted as an explicit cap: %v", err)
	}
	cfg.Runtime.TimelineConcludeSteps = -1
	if err := Validate(cfg); err == nil {
		t.Fatal("negative conclude steps should be rejected")
	}
}

func TestSubEventRetentionDefaultsToKeepAll(t *testing.T) {
	cfg := Default()
	if cfg.Runtime.TimelineSubEventRetention != 0 {
		t.Fatalf("subevent retention default = %d, want 0 (keep all)", cfg.Runtime.TimelineSubEventRetention)
	}
	cfg.Runtime.TimelineSubEventRetention = -1
	if err := Validate(cfg); err == nil {
		t.Fatal("negative subevent retention should be rejected")
	}
	cfg.Runtime.TimelineSubEventRetention = 5000
	if err := Validate(cfg); err != nil {
		t.Fatalf("positive retention should be accepted: %v", err)
	}
}
