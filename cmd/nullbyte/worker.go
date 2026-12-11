package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/guaidao2/nullbyte/internal/agent"
	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/mcp"
	"github.com/guaidao2/nullbyte/internal/policy"
	"github.com/guaidao2/nullbyte/internal/server"
	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
	"github.com/guaidao2/nullbyte/internal/tool"
)

// runTimelineWorker is the child half of timeline.ProcessWorker. It reads one
// task file, loads the same config/store/provider the dispatcher uses, runs
// exactly one assignment with the same AgentWorker logic, and writes the
// result file. It never opens a listener — the HTTP server stays with the
// parent process.
func runTimelineWorker(args []string) {
	fs := flag.NewFlagSet("timeline-worker", flag.ExitOnError)
	taskPath := fs.String("task", "", "worker task file to read")
	resultPath := fs.String("result", "", "worker result file to write")
	maxIterations := fs.Int("max-iterations", 0, "override worker loop iterations (0 = default)")
	transcriptPath := fs.String("transcript", "", "write runner events as JSONL (diagnostics)")
	_ = fs.Parse(args)
	if *taskPath == "" || *resultPath == "" {
		log.Fatal("timeline-worker: -task and -result are required")
	}
	raw, err := os.ReadFile(*taskPath)
	if err != nil {
		log.Fatalf("timeline-worker: read task: %v", err)
	}
	var task timeline.WorkerTaskFile
	if err := json.Unmarshal(raw, &task); err != nil {
		log.Fatalf("timeline-worker: parse task: %v", err)
	}
	if task.Input.Assignment.RunID == "" {
		log.Fatal("timeline-worker: task has no run id")
	}
	if task.Conclude && len(task.Observations) > 0 {
		// The dispatcher collected this digest from the parent-side
		// subtimeline; carry it into the tool-less conclusion prompt.
		task.Input.Observations = task.Observations
	}

	// Load the very same instance configuration the dispatcher used.
	if task.ConfigPath != "" {
		_ = os.Setenv("NULLBYTE_CONFIG", task.ConfigPath)
	}
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("timeline-worker: config: %v", err)
	}
	if task.DataDir != "" {
		cfg.DataDir = task.DataDir
	}
	if task.Workspace != "" {
		cfg.Workspace = task.Workspace
	}
	if err := os.MkdirAll(cfg.Workspace, 0o700); err != nil {
		log.Fatalf("timeline-worker: workspace: %v", err)
	}

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		log.Fatalf("timeline-worker: store: %v", err)
	}
	defer st.Close()
	tstore, err := timeline.NewWorker(st)
	if err != nil {
		log.Fatalf("timeline-worker: timeline store: %v", err)
	}
	tstore.SetSubEventRetention(cfg.Runtime.TimelineSubEventRetention)

	run, err := st.GetRun(task.Input.Assignment.RunID)
	if err != nil {
		log.Fatalf("timeline-worker: run: %v", err)
	}
	provider, model, err := workerProvider(cfg, run)
	if err != nil {
		log.Fatalf("timeline-worker: provider: %v", err)
	}

	mcpMgr := mcp.NewManager(cfg.MCP, cfg.Workspace)
	connectCtx, cancelConnect := context.WithTimeout(context.Background(), 20*time.Second)
	if err := mcpMgr.Connect(connectCtx); err != nil {
		log.Printf("timeline-worker: mcp: %v", err)
	}
	cancelConnect()
	defer mcpMgr.Close()

	var sink agent.Sink
	if *transcriptPath != "" {
		file, err := os.OpenFile(*transcriptPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			log.Fatalf("timeline-worker: transcript: %v", err)
		}
		defer file.Close()
		encoder := json.NewEncoder(file)
		sink = agent.SinkFunc(func(runID string, ev agent.Event) {
			_ = encoder.Encode(map[string]any{
				"ts": time.Now().UTC().Format(time.RFC3339Nano), "runId": runID,
				"kind": ev.Kind, "tool": ev.Tool, "summary": ev.Summary,
				"detail": ev.Detail, "reasoning": ev.Reasoning, "toolCalls": ev.ToolCalls,
			})
		})
	}
	// The tool-event side channel is separate from the transcript: the parent
	// tails only this file and turns each line into a subtimeline row. It lives
	// in the dispatcher-created scratch dir, outside the agent workspace.
	var toolEvents func(timeline.ToolEvent)
	if task.EventLog != "" {
		eventFile, err := os.OpenFile(task.EventLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			log.Fatalf("timeline-worker: event log: %v", err)
		}
		defer eventFile.Close()
		encoder := json.NewEncoder(eventFile)
		var mu sync.Mutex
		toolEvents = func(event timeline.ToolEvent) {
			mu.Lock()
			defer mu.Unlock()
			_ = encoder.Encode(event)
		}
	}
	if *maxIterations < 0 {
		*maxIterations = 0
	}
	log.Printf("timeline-worker: max iterations=%d (0 = unlimited)", *maxIterations)
	// The raw session archive is opt-in per run. The child never learns the
	// authoritative archive path: it streams records over its inherited stdout
	// pipe and the parent writes the hash-chained file.
	var archive agent.Archive
	var sidecar *timeline.SidecarArchive
	if task.ArchiveToStdout {
		sidecar = timeline.NewSidecarArchive(os.Stdout)
		archive = sidecar
	}
	worker := &timeline.AgentWorker{
		Store: st, TimelineStore: tstore, Config: cfg, Provider: provider, Model: model,
		Gate: policy.New(st, cfg), MaxIterations: *maxIterations, Sink: sink,
		ConcludeSteps: task.ConcludeSteps,
		ToolEvents:    toolEvents,
		Context:       server.WorkerPrompt(st, run),
		Archive:       archive,
		Tools: func(store.Run, string) *tool.Registry {
			return server.WorkerTools(cfg, mcpMgr)
		},
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var result timeline.WorkerResult
	if task.Conclude {
		result, err = worker.Conclude(ctx, task.Input, task.Failure)
	} else {
		result, err = worker.Run(ctx, task.Input)
	}
	if err != nil {
		log.Fatalf("timeline-worker: %v", err)
	}
	if sidecar != nil {
		// A failed sidecar write means the parent did not receive the complete
		// transcript. Fail the assignment instead of writing a success result.
		if closeErr := sidecar.Close(); closeErr != nil {
			log.Fatalf("timeline-worker: session archive: %v", closeErr)
		}
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		log.Fatalf("timeline-worker: encode result: %v", err)
	}
	if err := os.WriteFile(*resultPath, append(data, '\n'), 0o600); err != nil {
		log.Fatalf("timeline-worker: write result: %v", err)
	}
}

// workerProvider resolves the provider/model this run must use, preferring the
// run's own provider over the active default.
func workerProvider(cfg config.Config, run store.Run) (llm.Provider, string, error) {
	var chosen config.Provider
	found := false
	if run.ProviderID != "" {
		for _, p := range cfg.Providers {
			if p.ID == run.ProviderID {
				chosen, found = p, true
				break
			}
		}
	}
	if !found {
		chosen, found = cfg.Active()
	}
	if !found {
		return nil, "", errors.New("no active LLM provider")
	}
	provider, err := llm.New(llm.Config{
		ID: chosen.ID, Kind: chosen.Kind, BaseURL: chosen.BaseURL, APIKey: chosen.APIKey,
		Model: chosen.Model, MaxTokens: chosen.MaxTokens, MaxTokensField: chosen.MaxTokensField,
		ContextWindow: chosen.ContextWindow, ReasoningMode: chosen.ReasoningMode,
		ReasoningEffort: chosen.ReasoningEffort, ReasoningProfile: chosen.ReasoningProfile,
		Temperature: chosen.Temperature, TemperatureSet: chosen.TemperatureSet,
		Stream: llm.StreamConfigFromSeconds(cfg.Runtime.StreamFirstTokenSeconds, cfg.Runtime.StreamIdleSeconds, cfg.Runtime.StreamMaxRetries, cfg.Runtime.StreamRetryBudgetSeconds, cfg.Runtime.StreamAttemptMaxSeconds),
	}, nil)
	if err != nil {
		return nil, "", err
	}
	model := run.Model
	if model == "" {
		model = chosen.Model
	}
	if model == "" {
		return nil, "", errors.New("no model configured")
	}
	return provider, model, nil
}
