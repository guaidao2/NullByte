package main

import (
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

func TestApplySchedulerLimitsCarriesBatchFailureLimit(t *testing.T) {
	cfg := config.Default()
	service := &timeline.Service{}
	applySchedulerLimits(service, cfg.Runtime)
	if service.BatchFailureLimit != 3 {
		t.Fatalf("batch failure limit = %d, want config default 3", service.BatchFailureLimit)
	}
	if service.MaxWorkers != cfg.Runtime.TimelineWorkers {
		t.Fatalf("max workers = %d, want %d", service.MaxWorkers, cfg.Runtime.TimelineWorkers)
	}

	cfg.Runtime.TimelineBatchFailureLimit = 0
	applySchedulerLimits(service, cfg.Runtime)
	if service.BatchFailureLimit != 0 {
		t.Fatalf("explicit 0 should mean unlimited, got %d", service.BatchFailureLimit)
	}
}
