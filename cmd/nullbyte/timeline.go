package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

// runTimeline runs the evidence-native kernel for one existing run.
func runTimeline(args []string) {
	fs := flag.NewFlagSet("timeline", flag.ExitOnError)
	runID := fs.String("run", "", "existing run id")
	workerID := fs.String("worker", "cli-worker", "worker id for assignment claims")
	_ = fs.Parse(args)
	if *runID == "" {
		log.Fatal("timeline: -run is required")
	}
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if err := os.MkdirAll(cfg.Workspace, 0o755); err != nil {
		log.Fatalf("workspace: %v", err)
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	defer st.Close()
	run, err := st.GetRun(*runID)
	if err != nil {
		log.Fatalf("run: %v", err)
	}
	chosen, ok := cfg.Active()
	if !ok {
		log.Fatal("timeline: no active LLM provider")
	}
	provider, err := llm.New(llm.Config{
		ID: chosen.ID, Kind: chosen.Kind, BaseURL: chosen.BaseURL, APIKey: chosen.APIKey,
		Model: chosen.Model, MaxTokens: chosen.MaxTokens, MaxTokensField: chosen.MaxTokensField,
		ContextWindow: chosen.ContextWindow, ReasoningMode: chosen.ReasoningMode,
		ReasoningEffort: chosen.ReasoningEffort, ReasoningProfile: chosen.ReasoningProfile,
		Temperature: chosen.Temperature,
		Stream:      llm.StreamConfigFromSeconds(cfg.Runtime.StreamFirstTokenSeconds, cfg.Runtime.StreamIdleSeconds, cfg.Runtime.StreamMaxRetries, cfg.Runtime.StreamRetryBudgetSeconds, cfg.Runtime.StreamAttemptMaxSeconds),
	}, nil)
	if err != nil {
		log.Fatalf("provider: %v", err)
	}
	model := run.Model
	if model == "" {
		model = chosen.Model
	}
	tstore, err := timeline.New(st)
	if err != nil {
		log.Fatalf("timeline: %v", err)
	}
	if _, err := timeline.EnsureGoalForRun(context.Background(), tstore, run); err != nil {
		log.Fatalf("timeline goal: %v", err)
	}
	// The CLI may resume a run whose previous process died while it was still
	// marked active; return that run's claimed assignments to the queue rather
	// than waiting out the lease.
	if released, err := tstore.ReleaseRunAssignments(context.Background(), run.ID); err != nil {
		log.Printf("timeline recovery: %v", err)
	} else if released > 0 {
		log.Printf("timeline recovery: released %d orphaned assignment(s)", released)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		// Restore the default SIGINT behavior so a second Ctrl-C can kill a
		// wedged run instead of being swallowed by NotifyContext.
		stop()
	}()
	runCtx := ctx
	if seconds := cfg.Runtime.TimelineRunWallSeconds; seconds > 0 {
		var cancelWall context.CancelFunc
		runCtx, cancelWall = context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
		defer cancelWall()
	}
	teamCfg := timeline.TeamConfig{
		Enabled:         cfg.Runtime.TeamOpsEnabled(),
		BroadcastBudget: cfg.Runtime.TeamBroadcastBudget,
		WarRoomLimit:    cfg.Runtime.TeamWarRoomLimit,
		InboxInterval:   time.Duration(cfg.Runtime.TeamInboxIntervalMS) * time.Millisecond,
		MaxPostRunes:    cfg.Runtime.TeamPostMaxRunes,
	}
	if cfg.Runtime.TeamIdleReportSeconds > 0 {
		teamCfg.IdleReportAfter = time.Duration(cfg.Runtime.TeamIdleReportSeconds) * time.Second
	}
	processWorker := &timeline.ProcessWorker{
		ConfigPath: config.Path(), DataDir: cfg.DataDir, Workspace: cfg.Workspace,
		WorkerID: *workerID,
		// The canonical hard timeout is timelineAssignmentHardSeconds; the
		// deprecated timelineWorkerTimeoutSeconds is only a fallback. The
		// server uses the same RuntimeConfig method, so CLI and server cannot
		// disagree.
		Timeout: cfg.Runtime.WorkerHardTimeout(),
	}
	service := &timeline.Service{
		Store: tstore,
		Orchestrator: &timeline.Orchestrator{
			Store: tstore, MaxAssignments: cfg.Runtime.TimelineAssignments, MaxEvents: cfg.Runtime.TimelineEvents,
			Planner: &timeline.LLMPlanner{
				Provider: provider, Model: model, MaxTokens: 4000,
				Store: tstore, ReadBudget: cfg.Runtime.PlannerReadBudget(),
			},
			Team: teamCfg,
		},
		Workers: &timeline.WorkerService{
			Store: tstore, MaxEvents: cfg.Runtime.TimelineEvents, Team: teamCfg,
			SoftBudget:      cfg.Runtime.AssignmentSoftBudget(),
			BootstrapBudget: cfg.Runtime.BootstrapSoftBudget(),
			Secrets:         cfg.OperatorSecrets(),
			// Each assignment runs in a real child process, exactly like the
			// server does it: the CLI never runs a worker in-process.
			Worker: processWorker,
		},
		MaxWorkers:                cfg.Runtime.TimelineWorkers,
		DisableInitialExploration: !cfg.Runtime.ExplorationEnabled(),
		BootstrapBudget:           cfg.Runtime.BootstrapSoftBudget(),
	}
	plans, ran, runErr := service.Run(runCtx, run.ID, *workerID)
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		_ = st.PauseRunIfActive(run.ID, store.PauseReasonTimeout)
		_, _ = tstore.Append(context.WithoutCancel(runCtx), timeline.Event{
			RunID: run.ID, Actor: "orchestrator", Kind: timeline.EventRunStalled,
			Summary: "run wall clock exceeded",
			Body:    "the CLI run exceeded its configured wall clock and was paused",
		})
	}
	goal, _ := tstore.Goal(context.Background(), run.ID)
	findings, _ := tstore.Findings(context.Background(), run.ID, 0)
	assignments, _ := tstore.Assignments(context.Background(), run.ID, "")
	flags, _ := tstore.CapturedFlags(context.Background(), run.ID)
	out := map[string]any{
		"runId": run.ID, "plans": plans, "workersRun": ran, "goal": goal,
		"findings": findings, "assignments": assignments,
		// Display-only extraction from this run's EventEvidence bodies; not
		// proof and not part of finding verification.
		"extractedFlags": flags,
		"flagsNote":      "extracted from this run's EventEvidence bodies for display; not proof",
	}
	if strings.TrimSpace(service.LastStall) != "" {
		out["stalled"] = service.LastStall
	}
	if runErr != nil {
		out["error"] = runErr.Error()
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(out)
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		log.Printf("timeline run: %v", runErr)
		os.Exit(1)
	}
}
