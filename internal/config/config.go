// Package config loads and persists nullbyte's instance configuration.
package config

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// SchemaVersion is bumped when legacy config defaults need a one-time upgrade.
const SchemaVersion = 5

// Provider describes one LLM endpoint. Both OpenAI-compatible and Anthropic
// protocols are supported; the user supplies base URL, key and model.
type Provider struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"` // openai | anthropic
	BaseURL   string `json:"baseUrl"`
	APIKey    string `json:"apiKey"`
	Model     string `json:"model"`
	MaxTokens int    `json:"maxTokens,omitempty"`
	// MaxTokensField selects the OpenAI request key for the output cap.
	// "" = auto (reasoning models use max_completion_tokens), or explicit
	// "max_tokens" / "max_completion_tokens".
	MaxTokensField string `json:"maxTokensField,omitempty"`
	// ContextWindow is this channel's total context budget. 0 = inherit runtime.
	ContextWindow int `json:"contextWindow,omitempty"`
	// ReasoningMode is auto|on|off for reasoning-capable channels.
	ReasoningMode string `json:"reasoningMode,omitempty"`
	// ReasoningEffort is low|medium|high|max|xhigh|none; empty = model default.
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	// ReasoningProfile is auto|openai_compat|deepseek_compat|output_config_effort.
	// auto resolves DeepSeek by endpoint (matching CyberStrikeAI), otherwise it
	// falls back to OpenAI-compatible reasoning_effort.
	ReasoningProfile string  `json:"reasoningProfile,omitempty"`
	Temperature      float64 `json:"temperature,omitempty"`
	// TemperatureSet distinguishes "provider default" (false) from an explicit
	// temperature of 0 (true). Without it, temperature 0 was indistinguishable
	// from unset and the adapters omitted the field.
	TemperatureSet bool `json:"temperatureSet,omitempty"`
}

// AgentSettings is the single resolved model budget shared by the planner and
// every worker. There is exactly one resolver so the two paths cannot drift.
type AgentSettings struct {
	ContextWindow  int
	MaxTokens      int
	Temperature    float64
	TemperatureSet bool
}

// EffectiveAgentSettings resolves provider > runtime > built-in defaults.
// Zero on the provider means "inherit runtime"; zero on both means the default
// (1,000,000 context / 32,768 output tokens). Temperature comes from the
// provider channel (0 is a valid value).
func EffectiveAgentSettings(provider Provider, runtime RuntimeConfig) AgentSettings {
	contextWindow := provider.ContextWindow
	if contextWindow <= 0 {
		contextWindow = runtime.ContextWindow
	}
	if contextWindow <= 0 {
		contextWindow = 1_000_000
	}
	maxTokens := provider.MaxTokens
	if maxTokens <= 0 {
		maxTokens = runtime.MaxOutputTokens
	}
	if maxTokens <= 0 {
		maxTokens = 32768
	}
	return AgentSettings{
		ContextWindow:  contextWindow,
		MaxTokens:      maxTokens,
		Temperature:    provider.Temperature,
		TemperatureSet: provider.TemperatureSet || provider.Temperature != 0,
	}
}

// MCPServer describes one MCP endpoint. Transport is stdio or http.
type MCPServer struct {
	ID        string            `json:"id"`
	Transport string            `json:"transport"` // stdio | http
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	URL       string            `json:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Enabled   bool              `json:"enabled"`
}

// AuthConfig is the single personal account. An empty password hash means
// authentication is disabled (local-only default).
type AuthConfig struct {
	Enabled      bool   `json:"enabled"`
	Username     string `json:"username"`
	PasswordHash string `json:"passwordHash"`
	Secret       string `json:"secret"`
	SessionDays  int    `json:"sessionDays"`
	// SessionEpoch is bumped on logout so signed cookies issued before it stop
	// verifying. Without it a copied cookie stayed valid until expiry.
	SessionEpoch int64 `json:"sessionEpoch,omitempty"`
}

// RuntimeConfig holds agent loop limits.
type RuntimeConfig struct {
	MaxIterations    int  `json:"maxIterations"`
	MaxOutputTokens  int  `json:"maxOutputTokens"`
	MaxAutoTurns     int  `json:"maxAutoTurns"`
	ContextMessages  int  `json:"contextMessages"`
	ContextWindow    int  `json:"contextWindow"`
	ToolResultChars  int  `json:"toolResultChars"`
	AutoContinue     bool `json:"autoContinue"`
	AutoContinueWait int  `json:"autoContinueWaitSeconds"`
	// Timeline scheduler knobs. Zero values are normalized to the defaults
	// below, so existing config files remain valid.
	TimelineWorkers     int `json:"timelineWorkers"`
	TimelineAssignments int `json:"timelineAssignments"`
	TimelineEvents      int `json:"timelineEvents"`
	// TimelineBatchFailureLimit stops a run after this many consecutive
	// all-failed batches. 0 means no limit. Default 3.
	TimelineBatchFailureLimit int `json:"timelineBatchFailureLimit"`
	// TimelineConcludeSteps caps conclude's read-only tool rounds. 0 means no
	// round limit (the conclusion is bounded by ConcludeTimeout); >0 forces a
	// tool-less final summary after that many tool rounds.
	TimelineConcludeSteps int `json:"timelineConcludeSteps"`
	// TimelineSubEventRetention is how many tool subevents one assignment
	// keeps. 0 means retain all; >0 prunes the oldest beyond that count.
	TimelineSubEventRetention int `json:"timelineSubEventRetention"`
	// TimelineWorkerTimeoutSeconds is a hard child-process budget. Zero (the
	// default) means no handler-side deadline: only an external cancel stops a
	// worker. Set it only when a platform needs an explicit bound.
	TimelineWorkerTimeoutSeconds int `json:"timelineWorkerTimeoutSeconds"`
	// TimelineAssignmentSoftSeconds bounds one assignment's model/tool run.
	// 0 disables the soft budget; the worker is then only stopped by an
	// explicit hard timeout or a cancellation.
	TimelineAssignmentSoftSeconds int `json:"timelineAssignmentSoftSeconds"`
	// TimelineAssignmentHardSeconds is the hard child-process timeout. 0 means
	// no wall-clock cap (there is no hidden 30-minute fallback).
	TimelineAssignmentHardSeconds int `json:"timelineAssignmentHardSeconds"`
	// TimelineRunWallSeconds bounds one whole run. 0 means no run-level cap.
	TimelineRunWallSeconds int `json:"timelineRunWallSeconds"`
	// TimelineBootstrapSeconds enables the initial exploration pass and sets
	// its soft budget. 0 disables exploration (the planner runs immediately).
	TimelineBootstrapSeconds int `json:"timelineBootstrapSeconds"`
	// PlannerReadSeconds bounds the planner's on-demand timeline read loop by
	// wall clock. 0 means no wall clock (there is still no step cap).
	PlannerReadSeconds int `json:"plannerReadSeconds"`
	// TeamOps enables the war-room layer. Nil means enabled.
	TeamOps *bool `json:"teamOps,omitempty"`
	// TeamBroadcastBudget is the number of broadcast slots per inbox window.
	TeamBroadcastBudget int `json:"teamBroadcastBudget"`
	// TeamWarRoomLimit is the number of broadcasts shown in the planner view.
	TeamWarRoomLimit int `json:"teamWarRoomLimit"`
	// TeamInboxIntervalMS is the parent/worker inbox polling interval.
	TeamInboxIntervalMS int `json:"teamInboxIntervalMs"`
	// TeamPostMaxRunes caps one team message.
	TeamPostMaxRunes int `json:"teamPostMaxRunes"`
	// TeamIdleReportSeconds is the no-progress window before a stalled report.
	// Zero disables idle reports; it never terminates the worker either way.
	TeamIdleReportSeconds int `json:"teamIdleReportSeconds"`
	// Stream stability knobs for streaming model calls. These are transport
	// behavior, so a stalled stream is retried instead of consuming the
	// assignment's execution budget.
	//
	// StreamFirstTokenSeconds bounds connect+headers+the first content or
	// reasoning or tool delta. StreamIdleSeconds bounds the gap between deltas
	// once streaming has started. 0 disables the corresponding deadline.
	StreamFirstTokenSeconds int `json:"streamFirstTokenSeconds"`
	StreamIdleSeconds       int `json:"streamIdleSeconds"`
	// StreamMaxRetries is the number of extra attempts after the first one.
	// 0 disables retrying.
	StreamMaxRetries int `json:"streamMaxRetries"`
	// StreamRetryBudgetSeconds is the total wall clock one logical streaming
	// call may spend attempting and retrying. It stops (1+retries) attempts
	// from multiplying first-token/idle deadlines and eating an assignment or
	// planner read budget. 0 means no cumulative budget.
	StreamRetryBudgetSeconds int `json:"streamRetryBudgetSeconds"`
	// StreamAttemptMaxSeconds bounds how long one attempt may go without any
	// progress at all (no parsed data frame). The deadline resets on every
	// parsed frame and content delta, so a healthy long generation is never cut
	// by it while a silent or wedged attempt still is. It is the backstop for
	// the "both watchdogs disabled" combination (0/0); only when first-token,
	// idle and this are all 0 is one attempt truly unbounded. A retry attempt
	// is additionally clamped to the remaining retry budget. 0 disables it.
	StreamAttemptMaxSeconds int `json:"streamAttemptMaxSeconds"`
}

// TeamOpsEnabled reports whether the war-room layer is enabled. An absent
// field means enabled so older config files get the feature by default.
func (r RuntimeConfig) TeamOpsEnabled() bool {
	if r.TeamOps == nil {
		return true
	}
	return *r.TeamOps
}

// AssignmentSoftBudget returns the per-assignment soft budget. Zero means off.
func (r RuntimeConfig) AssignmentSoftBudget() time.Duration {
	return secondsDuration(r.TimelineAssignmentSoftSeconds)
}

// BootstrapSoftBudget returns the initial-exploration soft budget.
func (r RuntimeConfig) BootstrapSoftBudget() time.Duration {
	return secondsDuration(r.TimelineBootstrapSeconds)
}

// PlannerReadBudget returns the planner read-loop wall clock. Zero means off.
func (r RuntimeConfig) PlannerReadBudget() time.Duration {
	return secondsDuration(r.PlannerReadSeconds)
}

// WorkerHardTimeout is the effective child-process hard deadline. The
// assignment-specific field is canonical; the older worker-timeout field is a
// deprecated fallback used only when the canonical field is unset. CLI and
// server both call this method so the two paths cannot diverge.
func (r RuntimeConfig) WorkerHardTimeout() time.Duration {
	if r.TimelineAssignmentHardSeconds > 0 {
		return secondsDuration(r.TimelineAssignmentHardSeconds)
	}
	return secondsDuration(r.TimelineWorkerTimeoutSeconds)
}

// ExplorationEnabled reports whether the initial exploration pass runs.
func (r RuntimeConfig) ExplorationEnabled() bool {
	return r.TimelineBootstrapSeconds > 0
}

func secondsDuration(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// OperatorSecrets returns secret values the operator configured on this
// instance. They are the only values the subtimeline redactor may hide: target
// loot such as JWTs, cookies and admin tokens must stay visible for analysis.
//
// The list covers provider API keys, the host auth secret, and secret-valued
// MCP environment/header entries. MCP values enter the set only through an
// explicit credential key allowlist (whole key names or documented *_API_KEY /
// *_TOKEN / *_SECRET / *_PASSWORD style suffixes), never a substring match:
// AUTH_MODE, MONKEY, KEYBOARD_LAYOUT and TOKENIZERS_PARALLELISM are ordinary
// settings, and redacting their values corrupts unrelated tool output.
func (c Config) OperatorSecrets() []string {
	secrets := make([]string, 0, len(c.Providers)+len(c.MCP)*2+1)
	seen := map[string]bool{}
	add := func(value string) {
		value = strings.TrimSpace(value)
		if len(value) < minOperatorSecretLength || seen[value] {
			return
		}
		// A credential slot may still hold a mode/boolean ("AUTH=none",
		// "TOKEN=false", "SECRET=off"). Those are ordinary settings, not
		// secrets: redacting the literals "none"/"off" would corrupt unrelated
		// tool output (target evidence included). The cost is that a password
		// whose literal value is one of these words is not redacted.
		if isNonSecretOperatorValue(value) {
			return
		}
		seen[value] = true
		secrets = append(secrets, value)
	}
	addCredential := func(value string) {
		value = strings.TrimSpace(value)
		if len(value) < minOperatorSecretLength {
			return
		}
		add(value)
		// A header value is often stored with its scheme attached
		// ("Bearer mcp-header-token"). The bare credential is what a server
		// echoes back, so it is redacted too.
		if bare := strings.TrimSpace(stripCredentialScheme(value)); bare != "" {
			add(bare)
		}
	}
	for _, provider := range c.Providers {
		addCredential(provider.APIKey)
	}
	addCredential(c.Auth.Secret)
	for _, server := range c.MCP {
		for _, key := range sortedKeys(server.Env) {
			value := server.Env[key]
			if looksLikeSecretConfigKey(key) {
				addCredential(value)
			}
			// A URL-shaped value can carry HTTP basic credentials even when
			// its key (MCP_SERVER_URL, REDIS_URL, …) is not in the credential
			// allowlist: scheme://user:pass@host. The password and userinfo
			// are operator secrets regardless of the key name.
			for _, secret := range urlUserinfoSecrets(value) {
				add(secret)
			}
		}
		for _, key := range sortedKeys(server.Headers) {
			value := server.Headers[key]
			if looksLikeSecretConfigKey(key) {
				addCredential(value)
			}
			for _, secret := range urlUserinfoSecrets(value) {
				add(secret)
			}
		}
	}
	return secrets
}

const minOperatorSecretLength = 4

// nonSecretOperatorValues are mode/boolean literals that commonly appear in
// credential-shaped config slots (AUTH=none, TOKEN=false, SECRET=off). They are
// configuration values, not credentials, and must never enter the redactor:
// otherwise every occurrence of "none" or "auto" in target output is masked.
var nonSecretOperatorValues = map[string]bool{
	"none": true, "off": true, "on": true, "true": true, "false": true,
	"yes": true, "no": true, "auto": true, "enabled": true, "disabled": true,
	"manual": true, "basic": true, "bearer": true, "digest": true,
	"anonymous": true, "default": true, "null": true, "nil": true,
	"empty": true, "unset": true, "0": true, "1": true,
}

func isNonSecretOperatorValue(value string) bool {
	return nonSecretOperatorValues[strings.ToLower(strings.TrimSpace(value))]
}

// secretConfigKeyNames is the explicit allowlist of exact credential key names.
// Header names are normalized from "X-API-Key" to "X_API_KEY" before matching.
var secretConfigKeyNames = map[string]bool{
	"AUTHORIZATION":       true,
	"PROXY_AUTHORIZATION": true,
	// AUTH is the bare credential slot some container/MCP setups use; AUTH_MODE
	// and AUTH_TYPE must stay ordinary settings (they are not matched by an
	// exact name and no suffix covers them).
	"AUTH":              true,
	"API_KEY":           true,
	"APIKEY":            true,
	"ACCESS_KEY":        true,
	"PRIVATE_KEY":       true,
	"PASSPHRASE":        true,
	"TOKEN":             true,
	"SECRET":            true,
	"PASSWORD":          true,
	"PASSWD":            true,
	"PASS":              true,
	"PWD":               true,
	"PGPASSWORD":        true,
	"MYSQL_PWD":         true,
	"DB_PASS":           true,
	"SECRET_KEY_BASE":   true,
	"CREDENTIAL":        true,
	"CREDENTIALS":       true,
	"BEARER":            true,
	"GITHUB_PAT":        true,
	"SECRET_KEY":        true,
	"SIGNING_KEY":       true,
	"ENCRYPTION_KEY":    true,
	"JWT_KEY":           true,
	"APP_KEY":           true,
	"DATABASE_URL":      true,
	"DB_URL":            true,
	"DSN":               true,
	"CONNECTION_STRING": true,
}

// secretConfigKeySuffixes covers the documented wildcard forms
// ("*_API_KEY", "*_TOKEN", ...) without matching KEYBOARD_LAYOUT, MONKEY or a
// directory named PASSWORD_STORE_DIR. *_KEY is deliberately not a wildcard:
// PUBLIC_KEY/KEY_ID are public identifiers, so only the credential-bearing
// key names above (and their *_SIGNING_KEY style suffixes) are matched.
var secretConfigKeySuffixes = []string{
	"_API_KEY", "_APIKEY", "_ACCESS_KEY", "_PRIVATE_KEY", "_TOKEN",
	"_SECRET", "_PASSWORD", "_PASSWD", "_PASS", "_PWD", "_PASSPHRASE",
	"_CREDENTIAL", "_CREDENTIALS", "_KEY_BASE",
	"_PAT", "_SIGNING_KEY", "_ENCRYPTION_KEY", "_SECRET_KEY", "_JWT_KEY",
	"_APP_KEY",
}

func looksLikeSecretConfigKey(key string) bool {
	normalized := strings.ToUpper(strings.TrimSpace(key))
	normalized = strings.NewReplacer("-", "_", ".", "_", " ", "_").Replace(normalized)
	if secretConfigKeyNames[normalized] {
		return true
	}
	for _, suffix := range secretConfigKeySuffixes {
		if strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return false
}

// urlUserinfoSecrets extracts the credential parts of a URL-shaped config value
// (scheme://user:pass@host). It is value-based on purpose: the key may be
// MCP_SERVER_URL/REDIS_URL/anything, and a URL with a password is a credential
// regardless of its name. A username-only URL (https://jane@example.com) is
// not a credential: adding the bare username would redact ordinary names from
// target output. When a password is present the whole URL, the user:pass pair
// and the password alone are returned so a server echoing any of those forms
// is still redacted.
func urlUserinfoSecrets(value string) []string {
	value = strings.TrimSpace(value)
	if value == "" || !strings.Contains(value, "://") {
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.User == nil {
		return nil
	}
	username := parsed.User.Username()
	password, ok := parsed.User.Password()
	if !ok || password == "" {
		return nil
	}
	out := []string{value, password}
	if username != "" {
		out = append(out, username+":"+password)
	}
	return out
}

// stripCredentialScheme drops a leading Bearer/Basic/Token/Digest scheme so the
// bare value can be redacted on its own.
func stripCredentialScheme(value string) string {
	fields := strings.Fields(value)
	if len(fields) < 2 {
		return ""
	}
	switch strings.ToLower(fields[0]) {
	case "bearer", "basic", "token", "digest":
		return value[len(fields[0]):]
	}
	return ""
}

func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// Config is the whole instance configuration.
type Config struct {
	Version        int           `json:"version,omitempty"`
	Listen         string        `json:"listen"`
	DataDir        string        `json:"dataDir"`
	Workspace      string        `json:"workspace"`
	Skills         []string      `json:"skills"`
	Providers      []Provider    `json:"providers"`
	ActiveProvider string        `json:"activeProvider"`
	MCP            []MCPServer   `json:"mcp"`
	Runtime        RuntimeConfig `json:"runtime"`
	Auth           AuthConfig    `json:"auth"`
	// FullExportAllowLoopback is an explicit opt-in for downloading the
	// unredacted full archive without a login session from the loopback
	// interface. It is off by default: a local reverse proxy/tunnel also appears
	// as loopback, so an operator must decide this deliberately.
	FullExportAllowLoopback bool `json:"fullExportAllowLoopback,omitempty"`
	// UIHosts is an explicit allowlist of hostnames the UI may be served
	// under (reverse proxy / domain deployment). IP literals and localhost are
	// always accepted; anything else is rejected to block DNS rebinding.
	UIHosts []string `json:"uiHosts,omitempty"`
}

// Default returns a usable configuration with no providers configured yet.
// All runtime files live under the process working directory so the binary is
// portable and never spills data into the user's home directory.
func Default() Config {
	base := workingDir()
	return Config{
		Version:   SchemaVersion,
		Listen:    "127.0.0.1:8787",
		DataDir:   filepath.Join(base, "data"),
		Workspace: filepath.Join(base, "workspace"),
		Skills:    []string{filepath.Join(base, "skills")},
		Auth:      AuthConfig{Username: "bot", SessionDays: 7},
		Runtime: RuntimeConfig{
			MaxIterations:             0,
			MaxOutputTokens:           32768,
			MaxAutoTurns:              0,
			ContextMessages:           80,
			ContextWindow:             1000000,
			ToolResultChars:           24000,
			AutoContinue:              true,
			AutoContinueWait:          2,
			TimelineWorkers:           3,
			TimelineAssignments:       3,
			TimelineEvents:            120,
			TimelineBatchFailureLimit: 3,
			// Initial exploration keeps its historical behavior by default,
			// now with a five-minute soft budget instead of an unbounded pass.
			TimelineBootstrapSeconds: 300,
			// The planner's on-demand read loop gets two minutes by default.
			PlannerReadSeconds:    120,
			TeamOps:               boolPtr(true),
			TeamBroadcastBudget:   4,
			TeamWarRoomLimit:      8,
			TeamInboxIntervalMS:   200,
			TeamPostMaxRunes:      280,
			TeamIdleReportSeconds: 300,
			// A streaming call that never sends its first delta is abandoned
			// after a minute; a stream that goes quiet is abandoned after 90
			// seconds. Both are transport timeouts, so they never burn steps.
			StreamFirstTokenSeconds: 60,
			StreamIdleSeconds:       90,
			StreamMaxRetries:        3,
			// A whole logical stream call (all attempts plus backoff) gets
			// fifteen minutes. That is long enough for several full attempt
			// windows, so a single failed attempt can still be retried, while
			// the planner's own 120-second read window still bounds the
			// planner read loop separately.
			StreamRetryBudgetSeconds: 900,
			// One attempt may go 300 seconds without any parsed frame before
			// the transport gives up on it. The deadline resets on progress, so
			// a healthy stream that keeps producing deltas is never cut. The
			// default is intentionally shorter than the retry budget above:
			// (attempt max) < (retry budget), so one capped attempt leaves room
			// for at least one more try.
			StreamAttemptMaxSeconds: 300,
		},
	}
}

func boolPtr(value bool) *bool { return &value }

// Path resolves the config file location.
func Path() string {
	if p := strings.TrimSpace(os.Getenv("NULLBYTE_CONFIG")); p != "" {
		return p
	}
	return filepath.Join(workingDir(), "config.json")
}

func workingDir() string {
	if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
		return wd
	}
	return "."
}

// Load reads the config file, creating a default one when missing.
func Load() (Config, error) {
	cfg := Default()
	path := Path()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		applyEnv(&cfg)
		normalize(&cfg)
		if err := Validate(cfg); err != nil {
			return cfg, fmt.Errorf("invalid config defaults: %w", err)
		}
		if saveErr := Save(cfg); saveErr != nil {
			return cfg, saveErr
		}
		return cfg, nil
	}
	if err != nil {
		return cfg, fmt.Errorf("read config: %w", err)
	}
	// Default() already carries the current SchemaVersion. Reset it before
	// decoding so a config file without a version field is still seen as legacy.
	cfg.Version = 0
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}
	needSave := cfg.Auth.Secret == ""
	if cfg.Version < SchemaVersion {
		// Version 4 only adds stream stability defaults; keep the older
		// default lifts scoped to the configs they were written for so a v3
		// user's explicit values are not rewritten by the bump.
		if cfg.Version < 3 {
			upgradeLegacyDefaults(&cfg)
		}
		if cfg.Version < 4 {
			upgradeStreamDefaults(&cfg)
		}
		if cfg.Version < 5 {
			upgradeStreamTimeoutDefaults(&cfg)
		}
		cfg.Version = SchemaVersion
		needSave = true
	}
	if cfg.DataDir == "" {
		cfg.DataDir = filepath.Join(workingDir(), "data")
	}
	if cfg.Workspace == "" {
		cfg.Workspace = filepath.Join(cfg.DataDir, "workspace")
	}
	if len(cfg.Skills) == 0 {
		cfg.Skills = []string{filepath.Join(filepath.Dir(cfg.Workspace), "skills")}
	}
	normalize(&cfg)
	applyEnv(&cfg)
	if err := Validate(cfg); err != nil {
		return cfg, fmt.Errorf("invalid config %s: %w", path, err)
	}
	if needSave {
		_ = Save(cfg)
	}
	return cfg, nil
}

// upgradeLegacyDefaults lifts only the historical default values to the new
// baseline. The old 60-iteration / 40-auto-turn caps were defaults, not user
// choices; 0 now means unlimited and is the new default.
func upgradeLegacyDefaults(cfg *Config) {
	if cfg.Runtime.MaxOutputTokens == 8192 {
		cfg.Runtime.MaxOutputTokens = 32768
	}
	if cfg.Runtime.ContextWindow == 128000 {
		cfg.Runtime.ContextWindow = 1000000
	}
	if cfg.Runtime.MaxIterations == 60 {
		cfg.Runtime.MaxIterations = 0
	}
	if cfg.Runtime.MaxAutoTurns == 40 {
		cfg.Runtime.MaxAutoTurns = 0
	}
	for i := range cfg.Providers {
		if cfg.Providers[i].MaxTokens == 4096 {
			cfg.Providers[i].MaxTokens = 32768
		}
	}
}

// upgradeStreamDefaults seeds the schema-4 stream knobs. In older files a zero
// means "field absent", not the documented "0 = off", so give it the
// production default once during the upgrade.
func upgradeStreamDefaults(cfg *Config) {
	if cfg.Runtime.StreamFirstTokenSeconds == 0 {
		cfg.Runtime.StreamFirstTokenSeconds = 60
	}
	if cfg.Runtime.StreamIdleSeconds == 0 {
		cfg.Runtime.StreamIdleSeconds = 90
	}
	if cfg.Runtime.StreamMaxRetries == 0 {
		cfg.Runtime.StreamMaxRetries = 3
	}
	if cfg.Runtime.StreamRetryBudgetSeconds == 0 {
		cfg.Runtime.StreamRetryBudgetSeconds = 240
	}
	if cfg.Runtime.StreamAttemptMaxSeconds == 0 {
		cfg.Runtime.StreamAttemptMaxSeconds = 600
	}
}

// upgradeStreamTimeoutDefaults replaces the schema-4 pair whose numbers were
// self-contradictory: a 600-second attempt cap exceeded the 240-second retry
// budget, so one capped attempt consumed the whole budget and the "retry" could
// never start. Version 5 uses 300/900; custom values survive, except an
// explicit 600/240 pair, which is indistinguishable from the old default and is
// therefore migrated too (documented in docs/STREAM_STABILITY.md).
func upgradeStreamTimeoutDefaults(cfg *Config) {
	if cfg.Runtime.StreamAttemptMaxSeconds == 600 {
		cfg.Runtime.StreamAttemptMaxSeconds = 300
	}
	if cfg.Runtime.StreamRetryBudgetSeconds == 240 {
		cfg.Runtime.StreamRetryBudgetSeconds = 900
	}
}

// Save writes the config atomically with 0600 permissions.
func Save(cfg Config) error {
	path := Path()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Active returns the selected provider, or false when none is configured.
func (c Config) Active() (Provider, bool) {
	if c.ActiveProvider != "" {
		for _, p := range c.Providers {
			if p.ID == c.ActiveProvider {
				return p, true
			}
		}
	}
	if len(c.Providers) > 0 {
		return c.Providers[0], true
	}
	return Provider{}, false
}

// Public returns a copy with API keys masked, safe to send to the browser.
func (c Config) Public() Config {
	out := c
	out.Providers = make([]Provider, len(c.Providers))
	for i, p := range c.Providers {
		p.APIKey = MaskKey(p.APIKey)
		out.Providers[i] = p
	}
	out.MCP = make([]MCPServer, len(c.MCP))
	for i, m := range c.MCP {
		m.Env = maskMap(m.Env)
		m.Headers = maskMap(m.Headers)
		out.MCP[i] = m
	}
	out.Auth.PasswordHash = ""
	out.Auth.Secret = ""
	// The session epoch is server state, not a client-editable setting: leaking
	// it would let a config save roll back a logout.
	out.Auth.SessionEpoch = 0
	return out
}

func maskMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return in
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = MaskKey(value)
	}
	return out
}

// Normalize applies defaults and validates enum-like fields after a merge.
func Normalize(cfg *Config) { normalize(cfg) }

// Validate rejects user-supplied values instead of silently clamping them.
// Budgets are seconds and must not be negative; zero keeps its documented
// meaning (no budget / feature off).
func Validate(cfg Config) error {
	values := []struct {
		name  string
		value int
	}{
		{"timelineAssignmentSoftSeconds", cfg.Runtime.TimelineAssignmentSoftSeconds},
		{"timelineAssignmentHardSeconds", cfg.Runtime.TimelineAssignmentHardSeconds},
		{"timelineRunWallSeconds", cfg.Runtime.TimelineRunWallSeconds},
		{"timelineBootstrapSeconds", cfg.Runtime.TimelineBootstrapSeconds},
		{"plannerReadSeconds", cfg.Runtime.PlannerReadSeconds},
		{"streamFirstTokenSeconds", cfg.Runtime.StreamFirstTokenSeconds},
		{"streamIdleSeconds", cfg.Runtime.StreamIdleSeconds},
		{"streamMaxRetries", cfg.Runtime.StreamMaxRetries},
		{"streamRetryBudgetSeconds", cfg.Runtime.StreamRetryBudgetSeconds},
		{"streamAttemptMaxSeconds", cfg.Runtime.StreamAttemptMaxSeconds},
		{"timelineWorkerTimeoutSeconds", cfg.Runtime.TimelineWorkerTimeoutSeconds},
		{"timelineBatchFailureLimit", cfg.Runtime.TimelineBatchFailureLimit},
		{"timelineConcludeSteps", cfg.Runtime.TimelineConcludeSteps},
		{"timelineSubEventRetention", cfg.Runtime.TimelineSubEventRetention},
	}
	for _, item := range values {
		if item.value < 0 {
			return fmt.Errorf("runtime.%s must not be negative", item.name)
		}
	}
	if cfg.Runtime.ContextWindow < 0 || (cfg.Runtime.ContextWindow > 0 && cfg.Runtime.ContextWindow < 4096) {
		return fmt.Errorf("runtime.contextWindow must be 0 (inherit/default) or between 4096 and 1000000")
	}
	if cfg.Runtime.ContextWindow > 1_000_000 {
		return fmt.Errorf("runtime.contextWindow must be at most 1000000")
	}
	if cfg.Runtime.MaxOutputTokens < 0 || (cfg.Runtime.MaxOutputTokens > 0 && cfg.Runtime.MaxOutputTokens < 256) {
		return fmt.Errorf("runtime.maxOutputTokens must be 0 (inherit/default) or between 256 and 200000")
	}
	if cfg.Runtime.MaxOutputTokens > 200_000 {
		return fmt.Errorf("runtime.maxOutputTokens must be at most 200000")
	}
	for _, provider := range cfg.Providers {
		if provider.ContextWindow < 0 || (provider.ContextWindow > 0 && provider.ContextWindow < 4096) {
			return fmt.Errorf("provider %s contextWindow must be 0 (inherit) or between 4096 and 1000000", provider.ID)
		}
		if provider.ContextWindow > 1_000_000 {
			return fmt.Errorf("provider %s contextWindow must be at most 1000000", provider.ID)
		}
		if provider.MaxTokens < 0 || (provider.MaxTokens > 0 && provider.MaxTokens < 256) {
			return fmt.Errorf("provider %s maxTokens must be 0 (inherit) or between 256 and 200000", provider.ID)
		}
		if provider.MaxTokens > 200_000 {
			return fmt.Errorf("provider %s maxTokens must be at most 200000", provider.ID)
		}
		if provider.Temperature < 0 || provider.Temperature > 2 {
			return fmt.Errorf("provider %s temperature must be between 0 and 2", provider.ID)
		}
	}
	// A huge retry count is almost always a typo and would lock a call into a
	// near-infinite loop. The retry budget also bounds it, but reject the
	// value up front so the UI, CLI and server agree on the limit.
	if cfg.Runtime.StreamMaxRetries > 10 {
		return fmt.Errorf("runtime.streamMaxRetries must be at most 10")
	}
	// The stream timeouts are seconds and the runtime clamps them to one hour.
	// Reject a typo'd value at the API boundary instead of silently storing it
	// and clamping on the next load.
	if cfg.Runtime.StreamRetryBudgetSeconds > 3600 {
		return fmt.Errorf("runtime.streamRetryBudgetSeconds must be at most 3600")
	}
	if cfg.Runtime.StreamAttemptMaxSeconds > 3600 {
		return fmt.Errorf("runtime.streamAttemptMaxSeconds must be at most 3600")
	}
	return nil
}

// MaskKey keeps the last four characters for recognition.
func MaskKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 4 {
		return "****"
	}
	return "****" + key[len(key)-4:]
}

func normalize(cfg *Config) {
	roots := make([]string, 0, len(cfg.Skills))
	seen := map[string]bool{}
	for _, root := range cfg.Skills {
		root = strings.TrimSpace(root)
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		roots = append(roots, root)
	}
	if len(roots) == 0 {
		roots = []string{filepath.Join(filepath.Dir(cfg.Workspace), "skills")}
	}
	cfg.Skills = roots

	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		p.Kind = strings.ToLower(strings.TrimSpace(p.Kind))
		if p.Kind != "anthropic" {
			p.Kind = "openai"
		}
		p.BaseURL = strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
		if p.BaseURL == "" {
			if p.Kind == "anthropic" {
				p.BaseURL = "https://api.anthropic.com"
			} else {
				p.BaseURL = "https://api.openai.com/v1"
			}
		}
		p.ID = strings.TrimSpace(p.ID)
		if p.ID == "" {
			p.ID = "p-" + shortID(len(cfg.Providers)+1)
		}
		// Provider maxTokens/contextWindow keep 0 as "inherit runtime" so the
		// unified resolver can apply provider > runtime > default.
		p.MaxTokensField = strings.ToLower(strings.TrimSpace(p.MaxTokensField))
		switch p.MaxTokensField {
		case "max_tokens", "max_completion_tokens":
		default:
			p.MaxTokensField = ""
		}
		p.ReasoningMode = strings.ToLower(strings.TrimSpace(p.ReasoningMode))
		switch p.ReasoningMode {
		case "on", "off":
		default:
			p.ReasoningMode = "auto"
		}
		p.ReasoningEffort = strings.ToLower(strings.TrimSpace(p.ReasoningEffort))
		switch p.ReasoningEffort {
		case "none", "low", "medium", "high", "max", "xhigh":
		default:
			p.ReasoningEffort = ""
		}
		p.ReasoningProfile = strings.ToLower(strings.TrimSpace(p.ReasoningProfile))
		switch p.ReasoningProfile {
		case "openai_compat", "deepseek_compat", "output_config_effort":
		default:
			p.ReasoningProfile = "auto"
		}
		// Older configs only carry a nonzero temperature. Treat that as an
		// explicit setting; an explicit 0 must come with temperatureSet=true.
		if p.Temperature != 0 {
			p.TemperatureSet = true
		}
	}
	if cfg.Runtime.MaxIterations < 0 {
		cfg.Runtime.MaxIterations = 0
	}
	if cfg.Runtime.MaxAutoTurns < 0 {
		cfg.Runtime.MaxAutoTurns = 0
	}
	// Preserve a negative value so Load/Validate can reject it instead of
	// silently turning a typo into the default. Only 0 means "use default".
	if cfg.Runtime.MaxOutputTokens == 0 {
		cfg.Runtime.MaxOutputTokens = 32768
	}
	if cfg.Runtime.ContextMessages <= 0 {
		cfg.Runtime.ContextMessages = 80
	}
	// Note: persisted configs still normalize runtime 0 to the built-in default
	// here for backward compatibility. EffectiveAgentSettings also treats a raw
	// runtime 0 as "fall through to the default", so callers that bypass Load
	// (tests, explicit structs) see the same semantics.
	if cfg.Runtime.ContextWindow == 0 {
		cfg.Runtime.ContextWindow = 1000000
	}
	if cfg.Runtime.ToolResultChars <= 0 {
		cfg.Runtime.ToolResultChars = 24000
	}
	if cfg.Runtime.AutoContinueWait <= 0 {
		cfg.Runtime.AutoContinueWait = 2
	}
	if cfg.Runtime.TimelineWorkers <= 0 {
		cfg.Runtime.TimelineWorkers = 3
	}
	if cfg.Runtime.TimelineWorkers > 32 {
		cfg.Runtime.TimelineWorkers = 32
	}
	if cfg.Runtime.TimelineAssignments <= 0 {
		cfg.Runtime.TimelineAssignments = 3
	}
	if cfg.Runtime.TimelineAssignments > 20 {
		cfg.Runtime.TimelineAssignments = 20
	}
	if cfg.Runtime.TimelineEvents <= 0 {
		cfg.Runtime.TimelineEvents = 120
	}
	if cfg.Runtime.TimelineEvents > 2000 {
		cfg.Runtime.TimelineEvents = 2000
	}
	// A hard worker timeout is opt-in. Zero stays zero: no handler-side kill,
	// only an external cancel. The platform round boundary is the real clock.
	if cfg.Runtime.TimelineWorkerTimeoutSeconds < 0 {
		cfg.Runtime.TimelineWorkerTimeoutSeconds = 0
	}
	if cfg.Runtime.TimelineWorkerTimeoutSeconds > 86400 {
		cfg.Runtime.TimelineWorkerTimeoutSeconds = 86400
	}
	// Budgets are seconds; a negative value is meaningless. Normalize repairs
	// legacy/config-file input, while Validate rejects negatives from the API.
	if cfg.Runtime.TimelineAssignmentSoftSeconds < 0 {
		cfg.Runtime.TimelineAssignmentSoftSeconds = 0
	}
	if cfg.Runtime.TimelineAssignmentHardSeconds < 0 {
		cfg.Runtime.TimelineAssignmentHardSeconds = 0
	}
	if cfg.Runtime.TimelineRunWallSeconds < 0 {
		cfg.Runtime.TimelineRunWallSeconds = 0
	}
	if cfg.Runtime.TimelineBatchFailureLimit < 0 {
		cfg.Runtime.TimelineBatchFailureLimit = 0
	}
	if cfg.Runtime.TimelineConcludeSteps < 0 {
		cfg.Runtime.TimelineConcludeSteps = 0
	}
	if cfg.Runtime.TimelineSubEventRetention < 0 {
		cfg.Runtime.TimelineSubEventRetention = 0
	}
	if cfg.Runtime.TimelineBootstrapSeconds < 0 {
		cfg.Runtime.TimelineBootstrapSeconds = 0
	}
	if cfg.Runtime.PlannerReadSeconds < 0 {
		cfg.Runtime.PlannerReadSeconds = 0
	}
	if cfg.Runtime.TeamIdleReportSeconds > 86400 {
		cfg.Runtime.TeamIdleReportSeconds = 86400
	}
	if cfg.Runtime.StreamFirstTokenSeconds < 0 {
		cfg.Runtime.StreamFirstTokenSeconds = 0
	}
	if cfg.Runtime.StreamIdleSeconds < 0 {
		cfg.Runtime.StreamIdleSeconds = 0
	}
	if cfg.Runtime.StreamMaxRetries < 0 {
		cfg.Runtime.StreamMaxRetries = 0
	}
	if cfg.Runtime.StreamMaxRetries > 10 {
		cfg.Runtime.StreamMaxRetries = 10
	}
	if cfg.Runtime.StreamRetryBudgetSeconds < 0 {
		cfg.Runtime.StreamRetryBudgetSeconds = 0
	}
	if cfg.Runtime.StreamRetryBudgetSeconds > 3600 {
		cfg.Runtime.StreamRetryBudgetSeconds = 3600
	}
	if cfg.Runtime.StreamAttemptMaxSeconds < 0 {
		cfg.Runtime.StreamAttemptMaxSeconds = 0
	}
	if cfg.Runtime.StreamAttemptMaxSeconds > 3600 {
		cfg.Runtime.StreamAttemptMaxSeconds = 3600
	}
	if cfg.Auth.Username == "" {
		cfg.Auth.Username = "bot"
	}
	if cfg.Auth.SessionDays <= 0 {
		cfg.Auth.SessionDays = 7
	}
	if cfg.Auth.Secret == "" {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err == nil {
			cfg.Auth.Secret = base64.RawURLEncoding.EncodeToString(buf)
		}
	}
	cfg.Listen = strings.TrimSpace(cfg.Listen)
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8787"
	}
	for i := range cfg.MCP {
		m := &cfg.MCP[i]
		m.Transport = strings.ToLower(strings.TrimSpace(m.Transport))
		if m.Transport == "" {
			m.Transport = "stdio"
		}
		if m.ID == "" {
			m.ID = "mcp-" + shortID(i+1)
		}
	}
}

func applyEnv(cfg *Config) {
	if v := strings.TrimSpace(os.Getenv("NULLBYTE_DATA_DIR")); v != "" {
		cfg.DataDir = v
		cfg.Workspace = filepath.Join(v, "workspace")
		cfg.Skills = []string{filepath.Join(v, "skills")}
	}
	if v := strings.TrimSpace(os.Getenv("NULLBYTE_LISTEN")); v != "" {
		cfg.Listen = v
	}
}

func shortID(n int) string {
	return fmt.Sprintf("%04x", n)
}

// PlatformShell returns the default shell command for this OS.
func PlatformShell() string {
	if runtime.GOOS == "windows" {
		return "pwsh"
	}
	return "bash"
}
