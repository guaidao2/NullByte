package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/guaidao2/nullbyte/internal/agent"
	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/mcp"
	"github.com/guaidao2/nullbyte/internal/policy"
	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
	"github.com/guaidao2/nullbyte/internal/tool"
)

// Server wires configuration, storage, tools and the HTTP surface.
//
// It is timeline-only: a run is advanced by an explicit call to
// POST /api/runs/{id}/timeline/run, which drives the orchestrator and workers of
// internal/timeline. There is no background turn loop and no role roster.
type Server struct {
	mu        sync.RWMutex
	cfg       config.Config
	store     *store.Store
	mcp       *mcp.Manager
	providers map[string]llm.Provider
	hub       *Hub
	gate      *policy.Engine
	runs      *runTracker
	http      *http.Server
	version   string
	startedAt time.Time

	// tstore caches the timeline Store so a snapshot GET does not re-run the
	// schema DDL on every request.
	tstore *timeline.Store
	// runMu serializes concurrent timeline runs of the same run.
	runMu *keyedMutex
	// runCancels lets /timeline/cancel stop the in-flight run, not just wait
	// for it to finish.
	runCancels sync.Map
	// batchStops holds one atomic stop flag per running run. It lets a
	// commander stop the batch from claiming new work without cancelling the
	// workers already in flight.
	batchStops sync.Map
	// timelineRuns maps a running run ID to its Service, so the hint endpoint
	// can wake the planner without cancelling the worker batch.
	timelineRuns sync.Map
	// plannerFactory/workerFactory let tests inject a deterministic planner and
	// worker. Nil falls back to the real LLM-backed implementation.
	plannerFactory func(run store.Run, provider llm.Provider, model string) timeline.Planner
	workerFactory  func(run store.Run, provider llm.Provider, model string, gate agent.Gate) timeline.Worker
	// loginAttempts throttles password guessing per client address. It is
	// in-memory: a restart simply clears it.
	loginMu       sync.Mutex
	loginAttempts map[string]*loginAttempt
	// configMu serializes read-modify-write config updates (settings save vs
	// logout's session-epoch bump) so one cannot overwrite the other.
	configMu sync.Mutex
}

// New builds a server and connects configured MCP servers.
func New(cfg config.Config, st *store.Store, version string) (*Server, error) {
	s := &Server{
		cfg: cfg, store: st,
		providers: buildProviders(cfg), hub: NewHub(),
		runs:    newRunTracker(),
		runMu:   newKeyedMutex(),
		version: version, startedAt: time.Now(),
	}
	mcpMgr := mcp.NewManager(cfg.MCP, cfg.Workspace)
	connectCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	if err := mcpMgr.Connect(connectCtx); err != nil {
		log.Printf("mcp: %v", err)
	}
	cancel()
	s.mcp = mcpMgr

	// The gate is fully automatic: deny constraints plus hard blocking of
	// destructive commands. It never creates or waits on an approval.
	s.gate = policy.New(st, cfg)
	// The DB copy of the archive manifest lets a full export report what was
	// expected even when files are deleted/truncated. Startup also marks 0a781a4
	// runs (existing per-run directory, no marker) and flags their old
	// in-workspace archive as legacy; it is never imported or deleted.
	if tstore, err := s.timelineStore(); err == nil {
		timeline.SetArchiveManifestSink(func(manifest timeline.ArchiveManifest) error {
			return tstore.SaveArchiveManifest(manifest.RunID, manifest)
		})
		if isolated, migrateErr := timeline.MigrateRunLayouts(st, cfg.Workspace); migrateErr != nil {
			log.Printf("timeline: layout migration: %v", migrateErr)
		} else if isolated > 0 {
			log.Printf("timeline: layout migration: marked %d run(s) isolated", isolated)
		}
	} else {
		log.Printf("timeline: startup store: %v", err)
	}
	return s, nil
}

func buildProviders(cfg config.Config) map[string]llm.Provider {
	out := map[string]llm.Provider{}
	for _, p := range cfg.Providers {
		prov, err := llm.New(llm.Config{
			ID: p.ID, Kind: p.Kind, BaseURL: p.BaseURL, APIKey: p.APIKey,
			Model: p.Model, MaxTokens: p.MaxTokens, MaxTokensField: p.MaxTokensField,
			ContextWindow: p.ContextWindow, ReasoningMode: p.ReasoningMode,
			ReasoningEffort: p.ReasoningEffort, ReasoningProfile: p.ReasoningProfile,
			Temperature: p.Temperature, TemperatureSet: p.TemperatureSet,
			Stream: llm.StreamConfigFromSeconds(cfg.Runtime.StreamFirstTokenSeconds, cfg.Runtime.StreamIdleSeconds, cfg.Runtime.StreamMaxRetries, cfg.Runtime.StreamRetryBudgetSeconds, cfg.Runtime.StreamAttemptMaxSeconds),
		}, nil)
		if err != nil {
			log.Printf("provider %s: %v", p.ID, err)
			continue
		}
		out[p.ID] = prov
	}
	return out
}

type serverSink struct{ hub *Hub }

func (s serverSink) Emit(runID string, ev agent.Event) {
	s.hub.Broadcast(runID, map[string]any{"type": "event", "runId": runID, "event": ev})
}

func (s *Server) providerFor(run store.Run) (llm.Provider, string, bool) {
	s.mu.RLock()
	cfg := s.cfg
	providers := s.providers
	s.mu.RUnlock()

	var chosen config.Provider
	ok := false
	if run.ProviderID != "" {
		for _, p := range cfg.Providers {
			if p.ID == run.ProviderID {
				chosen, ok = p, true
				break
			}
		}
	}
	if !ok {
		chosen, ok = cfg.Active()
	}
	if !ok {
		return nil, "", false
	}
	prov := providers[chosen.ID]
	if prov == nil {
		built, err := llm.New(llm.Config{
			ID: chosen.ID, Kind: chosen.Kind, BaseURL: chosen.BaseURL, APIKey: chosen.APIKey,
			Model: chosen.Model, MaxTokens: chosen.MaxTokens, MaxTokensField: chosen.MaxTokensField,
			ContextWindow: chosen.ContextWindow, ReasoningMode: chosen.ReasoningMode,
			ReasoningEffort: chosen.ReasoningEffort, ReasoningProfile: chosen.ReasoningProfile,
			Temperature: chosen.Temperature, TemperatureSet: chosen.TemperatureSet,
			Stream: llm.StreamConfigFromSeconds(cfg.Runtime.StreamFirstTokenSeconds, cfg.Runtime.StreamIdleSeconds, cfg.Runtime.StreamMaxRetries, cfg.Runtime.StreamRetryBudgetSeconds, cfg.Runtime.StreamAttemptMaxSeconds),
		}, nil)
		if err != nil {
			return nil, "", false
		}
		prov = built
	}
	model := run.Model
	if model == "" {
		model = chosen.Model
	}
	if model == "" {
		return nil, "", false
	}
	return prov, model, true
}

// Config returns a copy of the current configuration.
func (s *Server) Config() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// ApplyConfig persists and applies a new configuration.
func (s *Server) ApplyConfig(in config.Config) error {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	return s.applyConfigLocked(in)
}

// mutateConfig applies a read-modify-write update while holding configMu, so a
// concurrent settings save cannot lose the change (and vice versa).
func (s *Server) mutateConfig(update func(*config.Config) error) error {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()
	if err := update(&cfg); err != nil {
		return err
	}
	return s.applyConfigLocked(cfg)
}

// applyConfigLocked is ApplyConfig's body; the caller holds configMu.
func (s *Server) applyConfigLocked(in config.Config) error {
	if err := config.Validate(in); err != nil {
		return err
	}
	s.mu.RLock()
	prev := s.cfg
	s.mu.RUnlock()

	for i := range in.Providers {
		p := &in.Providers[i]
		if strings.Contains(p.APIKey, "****") || p.APIKey == "" {
			matched := false
			for _, old := range prev.Providers {
				if old.ID == p.ID {
					p.APIKey = old.APIKey
					matched = true
					break
				}
			}
			if !matched {
				// The provider id is editable. Recover a masked key by its
				// visible suffix only when exactly one old key matches; two
				// providers can share the same last four characters.
				candidate := ""
				matches := 0
				for _, old := range prev.Providers {
					if old.APIKey != "" && config.MaskKey(old.APIKey) == p.APIKey {
						candidate = old.APIKey
						matches++
					}
				}
				if matches == 1 {
					p.APIKey = candidate
					matched = true
				}
			}
			if !matched {
				p.APIKey = ""
			}
		}
	}
	for i := range in.MCP {
		old, ok := findMCPServer(prev.MCP, in.MCP[i].ID)
		if !ok {
			old, ok = findMCPServerByShape(prev.MCP, in.MCP[i])
		}
		if !ok {
			// If the server was renamed and re-pointed in the same save there
			// is no previous secret to restore; clear masked placeholders so a
			// literal "****abcd" is never persisted as a credential.
			in.MCP[i].Env = clearMaskedMap(in.MCP[i].Env)
			in.MCP[i].Headers = clearMaskedMap(in.MCP[i].Headers)
			continue
		}
		in.MCP[i].Env = restoreMaskedMap(in.MCP[i].Env, old.Env)
		in.MCP[i].Headers = restoreMaskedMap(in.MCP[i].Headers, old.Headers)
	}
	if in.Auth.Secret == "" {
		in.Auth.Secret = prev.Auth.Secret
	}
	if in.Auth.PasswordHash == "" {
		in.Auth.PasswordHash = prev.Auth.PasswordHash
	}
	if in.Auth.Username == "" {
		in.Auth.Username = prev.Auth.Username
	}
	if in.Auth.SessionDays <= 0 {
		in.Auth.SessionDays = prev.Auth.SessionDays
	}
	// The epoch is owned by the server. A client round-trip always carries the
	// stale value (or zero), so never let it overwrite the current one.
	in.Auth.SessionEpoch = prev.Auth.SessionEpoch
	// Union the UI host allowlist: a stale tab saving its cached config must
	// not drop a host another tab just added.
	in.UIHosts = unionHosts(prev.UIHosts, in.UIHosts)
	if in.Auth.PasswordHash != "" {
		in.Auth.Enabled = true
	}
	if in.Version < config.SchemaVersion {
		in.Version = config.SchemaVersion
	}
	if err := config.Save(in); err != nil {
		return err
	}
	providers := buildProviders(in)
	mcpMgr := mcp.NewManager(in.MCP, in.Workspace)
	connectCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	if err := mcpMgr.Connect(connectCtx); err != nil {
		log.Printf("mcp reload: %v", err)
	}
	cancel()

	s.mu.Lock()
	oldMCP := s.mcp
	s.cfg = in
	s.providers = providers
	s.mcp = mcpMgr
	s.mu.Unlock()

	if oldMCP != nil {
		oldMCP.Close()
	}
	s.gate.SetConfig(in)
	return nil
}

type mcpAdapter struct{ m *mcp.Manager }

func (a mcpAdapter) Tools() []tool.MCPTool {
	var out []tool.MCPTool
	for _, t := range a.m.Tools() {
		out = append(out, tool.MCPTool{Server: t.Server, Name: t.Name, Description: t.Description, Schema: t.Schema})
	}
	return out
}

func (a mcpAdapter) Call(ctx context.Context, server, toolName string, args json.RawMessage) (string, error) {
	return a.m.Call(ctx, server, toolName, args)
}

// Handler builds the HTTP router.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/auth/status", s.handleAuthStatus)
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("POST /api/auth/password", s.handleSetPassword)
	mux.HandleFunc("GET /api/config", s.handleConfigGet)
	mux.HandleFunc("PUT /api/config", s.handleConfigPut)
	mux.HandleFunc("GET /api/mcp", s.handleMCP)
	mux.HandleFunc("POST /api/mcp/test", s.handleMCPTest)
	mux.HandleFunc("POST /api/mcp/reconnect", s.handleMCPReconnect)
	mux.HandleFunc("GET /api/dashboard", s.handleDashboard)
	mux.HandleFunc("GET /api/findings", s.handleAllFindings)
	mux.HandleFunc("POST /api/findings/{id}/status", s.handleFindingStatus)
	mux.HandleFunc("GET /api/assets", s.handleAllAssets)
	mux.HandleFunc("GET /api/tasks", s.handleAllTasks)
	mux.HandleFunc("GET /api/tasks/{id}", s.handleTaskDetail)
	mux.HandleFunc("POST /api/tasks/{id}/cancel", s.handleTaskCancel)
	mux.HandleFunc("GET /api/projects", s.handleListProjects)
	mux.HandleFunc("POST /api/projects", s.handleCreateProject)
	mux.HandleFunc("GET /api/projects/{id}", s.handleGetProject)
	mux.HandleFunc("PUT /api/projects/{id}", s.handleUpdateProject)
	mux.HandleFunc("DELETE /api/projects/{id}", s.handleDeleteProject)
	mux.HandleFunc("GET /api/projects/{id}/conversations", s.handleProjectConversations)
	mux.HandleFunc("POST /api/projects/{id}/conversations", s.handleCreateProjectConversation)
	mux.HandleFunc("GET /api/projects/{id}/board", s.handleProjectBoard)
	mux.HandleFunc("POST /api/projects/{id}/board", s.handleProjectBoard)
	mux.HandleFunc("GET /api/projects/{id}/memory", s.handleProjectMemory)
	mux.HandleFunc("POST /api/projects/{id}/memory", s.handleProjectMemory)

	mux.HandleFunc("GET /api/runs", s.handleListRuns)
	mux.HandleFunc("POST /api/runs", s.handleCreateRun)
	mux.HandleFunc("GET /api/runs/{id}", s.handleGetRun)
	mux.HandleFunc("PATCH /api/runs/{id}", s.handleRenameRun)
	mux.HandleFunc("DELETE /api/runs/{id}", s.handleDeleteRun)
	mux.HandleFunc("GET /api/runs/{id}/export", s.handleExportRun)
	mux.HandleFunc("GET /api/runs/{id}/messages", s.handleMessages)
	mux.HandleFunc("POST /api/runs/{id}/messages", s.handlePostMessage)
	mux.HandleFunc("POST /api/runs/{id}/stop", s.handleStop)
	mux.HandleFunc("POST /api/runs/{id}/resume", s.handleResume)
	mux.HandleFunc("GET /api/runs/{id}/snapshot", s.handleSnapshot)
	mux.HandleFunc("GET /api/runs/{id}/timeline", s.handleTimelineSnapshot)
	mux.HandleFunc("GET /api/runs/{id}/team/messages", s.handleTeamMessages)
	mux.HandleFunc("GET /api/runs/{id}/timeline/overview", s.handleTimelineOverview)
	mux.HandleFunc("GET /api/runs/{id}/timeline/frontier", s.handleTimelineFrontier)
	mux.HandleFunc("GET /api/runs/{id}/timeline/get", s.handleTimelineGet)
	mux.HandleFunc("GET /api/runs/{id}/timeline/search", s.handleTimelineSearch)
	mux.HandleFunc("POST /api/runs/{id}/timeline/run", s.handleTimelineRun)
	mux.HandleFunc("POST /api/runs/{id}/timeline/cancel", s.handleTimelineCancel)
	mux.HandleFunc("POST /api/runs/{id}/timeline/pause-batch", s.handleTimelinePauseBatch)
	mux.HandleFunc("POST /api/runs/{id}/timeline/reopen", s.handleTimelineReopen)
	mux.HandleFunc("POST /api/runs/{id}/timeline/hint", s.handleTimelineHint)
	mux.HandleFunc("GET /api/runs/{id}/subtimeline/{assignmentId}", s.handleTimelineSubtimeline)
	mux.HandleFunc("GET /api/runs/{id}/graph", s.handleGraph)
	mux.HandleFunc("GET /api/runs/{id}/findings", s.handleFindings)
	mux.HandleFunc("GET /api/runs/{id}/assets", s.handleAssets)
	mux.HandleFunc("GET /api/runs/{id}/evidence", s.handleEvidence)
	mux.HandleFunc("GET /api/runs/{id}/report", s.handleReport)
	mux.HandleFunc("GET /api/runs/{id}/events", s.handleEvents)
	mux.HandleFunc("GET /api/runs/{id}/events/stream", s.handleStream)
	mux.HandleFunc("GET /api/runs/{id}/tasks", s.handleTasks)
	mux.HandleFunc("GET /api/runs/{id}/audit", s.handleAudit)
	mux.HandleFunc("POST /api/runs/{id}/goals", s.handleAddGoal)

	mux.Handle("/", s.staticHandler())
	return recoverMiddleware(s.hostGuard(sameOrigin(s.authMiddleware(mux))))
}

// hostGuard closes the DNS-rebinding path to the API. A page on
// attacker.example can reach 127.0.0.1 after rebinding DNS, but every request
// it sends still carries Host: attacker.example. Only IP literals, localhost,
// the configured listen host and an explicit UIHosts allowlist are accepted;
// the check runs for every request, with or without Origin, so a same-origin
// fetch after rebinding cannot slip through.
func (s *Server) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the config per request so a saved uiHosts takes effect without
		// a restart.
		cfg := s.Config()
		host := normalizeHost(r.Host)
		if !allowedUIAccessHost(host, configuredHost(cfg.Listen), cfg.UIHosts) {
			http.Error(w, "host rejected", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// unionHosts merges two host allowlists, keeping the first occurrence of each
// normalized entry.
func unionHosts(existing, incoming []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(existing)+len(incoming))
	for _, list := range [][]string{existing, incoming} {
		for _, host := range list {
			host = strings.TrimSpace(host)
			key := normalizeHost(host)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, host)
		}
	}
	return out
}

// configuredHost returns the non-wildcard listen host, or "" for wildcard
// listeners (which accept any IP literal but no DNS name).
func configuredHost(listen string) string {
	host := listen
	if h, _, err := net.SplitHostPort(listen); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "" || host == "0.0.0.0" || host == "::" {
		return ""
	}
	return host
}

func normalizeHost(host string) string {
	host = strings.TrimSpace(strings.ToLower(host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.Trim(host, "[]")
}

// allowedUIAccessHost decides whether a Host header may reach the API. IP
// literals and localhost can never be produced by DNS rebinding; a DNS name is
// accepted only when it is the configured listen host or explicitly allowed.
func allowedUIAccessHost(host, configured string, uiHosts []string) bool {
	if host == "" {
		return false
	}
	if configured != "" && host == configured {
		return true
	}
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return true
	}
	if net.ParseIP(host) != nil {
		return true
	}
	for _, allowed := range uiHosts {
		if normalizeHost(allowed) == host {
			return true
		}
	}
	return false
}

// ListenAndServe starts the HTTP server.
func (s *Server) ListenAndServe() error {
	s.mu.RLock()
	addr := s.cfg.Listen
	authEnabled := s.cfg.Auth.Enabled
	s.mu.RUnlock()
	if !listenIsLoopback(addr) && !authEnabled {
		log.Printf("WARNING: listening on %s without a password — anyone who can reach this port can run commands as this user; set a password before exposing it", addr)
	}
	s.http = &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// ReadTimeout bounds a request that opens the connection and then
		// dribbles its body; SSE stays open on write, which this does not cap.
		ReadTimeout: 60 * time.Second,
		IdleTimeout: 120 * time.Second,
	}
	log.Printf("NullByte %s listening on http://%s", s.version, addr)
	return s.http.ListenAndServe()
}

func listenIsLoopback(addr string) bool {
	host := configuredHost(addr)
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Shutdown stops MCP clients, the HTTP server and the database.
func (s *Server) Shutdown(ctx context.Context) {
	s.runCancels.Range(func(_, value any) bool {
		value.(context.CancelFunc)()
		return true
	})
	if s.mcp != nil {
		s.mcp.Close()
	}
	if s.http != nil {
		_ = s.http.Shutdown(ctx)
	}
	if s.store != nil {
		_ = s.store.Close()
	}
}

func recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic serving %s: %v", r.URL.Path, rec)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// staticHandler serves the embedded SPA with an index fallback.
func (s *Server) staticHandler() http.Handler {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		return http.NotFoundHandler()
	}
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The API contract must not depend on whether the UI bundle was
			// built. Tests (and a source checkout) run without dist; an unknown
			// /api route is still a real 404, never a 200 HTML placeholder.
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeErr(w, http.StatusNotFound, errors.New("not found"))
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, placeholderHTML)
		})
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Unknown API routes must be real 404s, not the SPA index. This is how
		// removed surfaces (e.g. approvals) stay removed instead of looking alive.
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeErr(w, http.StatusNotFound, errors.New("not found"))
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "" {
			path = "index.html"
		}
		if _, err := fs.Stat(sub, path); err != nil {
			if strings.Contains(path, ".") {
				http.NotFound(w, r)
				return
			}
			r.URL.Path = "/"
		}
		fileServer.ServeHTTP(w, r)
	})
}

var (
	errNotConfigured = errors.New("LLM 端点尚未配置：请在设置里填写 base URL、API Key 与模型名")
	// errLegacyLoopRemoved is returned by the v1.0.7 endpoints that drove the
	// removed background turn loop. They are kept as explicit refusals instead
	// of being silently dropped, so old clients get a clear message.
	errLegacyLoopRemoved = errors.New("v1.0.7 主循环已移除：本版本只跑时间线，请用 POST /api/runs/{id}/timeline/run")
	errLegacyStopResume  = errors.New("v1.0.7 后台循环已移除：时间线没有可停止/恢复的后台轮次；重开目标请用 POST /api/runs/{id}/timeline/reopen")
)

// runTracker records which runs have an in-flight timeline execution inside
// this process. A timeline run is executed synchronously by whoever calls the
// API or CLI, so "running" is process-local state, never a persisted column.
type runTracker struct {
	mu     sync.Mutex
	active map[string]int
}

func newRunTracker() *runTracker { return &runTracker{active: map[string]int{}} }

func (t *runTracker) begin(runID string) {
	t.mu.Lock()
	t.active[runID]++
	t.mu.Unlock()
}

func (t *runTracker) end(runID string) {
	t.mu.Lock()
	if t.active[runID] > 1 {
		t.active[runID]--
	} else {
		delete(t.active, runID)
	}
	t.mu.Unlock()
}

func (t *runTracker) Running(runID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[runID] > 0
}

// running reports whether this process is currently advancing the run.
func (s *Server) running(runID string) bool {
	if s.runs == nil {
		return false
	}
	return s.runs.Running(runID)
}

// keyedMutex hands out one mutex per key, so two concurrent requests for the
// same run serialize while different runs stay independent. Unused entries are
// dropped on unlock to keep the map small.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedLock
}

type keyedLock struct {
	mu   sync.Mutex
	refs int
}

func newKeyedMutex() *keyedMutex { return &keyedMutex{locks: map[string]*keyedLock{}} }

// Lock blocks until the lock for key is free and returns its unlock func.
func (k *keyedMutex) Lock(key string) func() {
	k.mu.Lock()
	entry, ok := k.locks[key]
	if !ok {
		entry = &keyedLock{}
		k.locks[key] = entry
	}
	entry.refs++
	k.mu.Unlock()

	entry.mu.Lock()
	return func() { k.unlockEntry(key, entry) }
}

// TryLock takes the lock only if it is free. It is used for run endpoints so a
// second POST returns 409 immediately instead of blocking for a whole run.
func (k *keyedMutex) TryLock(key string) (func(), bool) {
	k.mu.Lock()
	entry, ok := k.locks[key]
	if !ok {
		entry = &keyedLock{}
		k.locks[key] = entry
	}
	entry.refs++
	k.mu.Unlock()
	if !entry.mu.TryLock() {
		k.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
		return nil, false
	}
	return func() { k.unlockEntry(key, entry) }, true
}

func (k *keyedMutex) unlockEntry(key string, entry *keyedLock) {
	entry.mu.Unlock()
	k.mu.Lock()
	entry.refs--
	if entry.refs == 0 {
		delete(k.locks, key)
	}
	k.mu.Unlock()
}

const placeholderHTML = `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><title>NullByte</title>
<body style="font-family:system-ui,sans-serif;max-width:680px;margin:12vh auto;line-height:1.6;background:#0a0d13;color:#dbe4f3">
<h1>NullByte</h1><p>Web UI 尚未构建。运行 <code>./scripts/build.sh</code>（需要 Node.js），或把 <code>web/dist</code> 复制到 <code>internal/server/dist</code> 后重新编译。</p>
<p>API 已可用：<a style="color:#8bbcff" href="/api/health">/api/health</a></p></body></html>`

func findMCPServer(servers []config.MCPServer, id string) (config.MCPServer, bool) {
	for _, server := range servers {
		if server.ID == id {
			return server, true
		}
	}
	return config.MCPServer{}, false
}

// findMCPServerByShape recovers the previous secret map after the user renames
// a server: match the transport plus its command/URL, not the editable id.
func findMCPServerByShape(servers []config.MCPServer, target config.MCPServer) (config.MCPServer, bool) {
	for _, server := range servers {
		if server.Transport != target.Transport {
			continue
		}
		if target.Transport == "http" && target.URL != "" && server.URL == target.URL {
			return server, true
		}
		if target.Transport == "stdio" && target.Command != "" && server.Command == target.Command && strings.Join(server.Args, "\x00") == strings.Join(target.Args, "\x00") {
			return server, true
		}
	}
	return config.MCPServer{}, false
}

func restoreMaskedMap(current, previous map[string]string) map[string]string {
	if len(current) == 0 || len(previous) == 0 {
		return current
	}
	for key, value := range current {
		if strings.Contains(value, "****") {
			if old, ok := previous[key]; ok {
				current[key] = old
			}
		}
	}
	return current
}

func clearMaskedMap(current map[string]string) map[string]string {
	for key, value := range current {
		if strings.Contains(value, "****") {
			current[key] = ""
		}
	}
	return current
}
