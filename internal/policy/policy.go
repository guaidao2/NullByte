// Package policy implements the automatic tool-call gate: explicit deny
// constraints and hard destructive-command blocking, both audited.
//
// There is no approval mode. A call is allowed or refused immediately and
// automatically; nothing ever waits for a human decision.
package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"sync"

	"github.com/guaidao2/nullbyte/internal/agent"
	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/store"
)

// Engine enforces deny constraints, blocks destructive commands and writes the
// audit log.
type Engine struct {
	Store  *store.Store
	Config config.Config

	mu sync.RWMutex
}

// New builds an engine.
func New(st *store.Store, cfg config.Config) *Engine {
	return &Engine{Store: st, Config: cfg}
}

// SetConfig updates the runtime policy for future calls.
func (e *Engine) SetConfig(cfg config.Config) {
	e.mu.Lock()
	e.Config = cfg
	e.mu.Unlock()
}

// destructive lists literal patterns matched against the normalized command.
// This is a best-effort guard against accidental irreversible operations (the
// model fumbling `rm -rf /`), not a security boundary: a determined author can
// always wrap the same effect in a shell variable or an interpreter. The listed
// patterns also cover the whitespace/quote/flag-order variants that used to
// slip past a raw substring match.
var destructive = []string{
	"rm --no-preserve-root", "find / -delete",
	"find / -exec rm", "mkfs", "dd if=", "of=/dev/", "> /dev/sd",
	"shutdown", "reboot", "poweroff",
	":(){", "format c:",
	"remove-item -recurse -force c:\\", "remove-item -force -recurse c:\\",
	"mimikatz", "secretsdump", "lsass",
	"/etc/shadow", "| sh", "|sh", "| bash", "|bash", "powershell -enc", "base64 -d | sh",
}

// Authorize decides one tool call automatically. Deny constraints win over
// everything; destructive shell commands are refused so nothing irreversible
// runs unattended. Everything else proceeds and is audited.
func (e *Engine) Authorize(_ context.Context, run store.Run, taskID string, call llm.ToolCall) (agent.Decision, error) {
	if run.ID == "" {
		return agent.Decision{Allowed: false, Reason: "无法确认所属任务"}, nil
	}
	command := extractCommand(call.Name, call.Arguments)
	// Match constraints against the decoded argument values as well as the raw
	// JSON: `{"url":"http:\/\/blocked.example"}` means the same thing as the
	// plain form, and a deny constraint must win in both spellings.
	haystack := command + " " + decodeArguments(call.Arguments)

	// Explicit deny constraints win over everything.
	reason, constraintErr := e.denyConstraint(run.ID, haystack)
	if constraintErr != nil {
		// Fail closed: if the constraint list cannot be read, the gate cannot
		// prove that the call is allowed.
		e.audit(run.ID, taskID, call.Name, "deny", "policy unavailable: "+constraintErr.Error(), command)
		return agent.Decision{Allowed: false, Reason: "无法读取禁止约束，已拒绝本次调用"}, nil
	}
	if reason != "" {
		e.audit(run.ID, taskID, call.Name, "deny", reason, command)
		return agent.Decision{Allowed: false, Reason: reason}, nil
	}

	// Destructive commands are refused automatically. There is no approval
	// queue to fall back on, so the gate must never let them through.
	if isDestructive(call.Name, command) {
		e.audit(run.ID, taskID, call.Name, "deny", "destructive command blocked", command)
		return agent.Decision{Allowed: false, Reason: "破坏性命令被自动拒绝：请拆成范围明确的具体命令"}, nil
	}

	e.audit(run.ID, taskID, call.Name, "allow", "", command)
	return agent.Decision{Allowed: true}, nil
}

func (e *Engine) denyConstraint(runID, haystack string) (string, error) {
	constraints, err := e.Store.ListConstraints(runID)
	if err != nil {
		return "", err
	}
	lower := strings.ToLower(haystack)
	for _, c := range constraints {
		if c.Kind != "deny" || !c.Active {
			continue
		}
		text := strings.ToLower(strings.TrimSpace(c.Text))
		if text == "" {
			continue
		}
		if strings.Contains(lower, text) {
			return "命中禁止约束：" + c.Text, nil
		}
	}
	return "", nil
}

// isDestructive reports commands that must never run unattended.
func isDestructive(toolName, command string) bool {
	if toolName != "shell" {
		return false
	}
	text := normalizeCommand(command)
	for _, pattern := range destructive {
		if strings.Contains(text, pattern) {
			return true
		}
	}
	return destructiveCommand(text, 0)
}

// destructiveCommand unwraps the usual ways a model "writes it more clearly"
// and judges the underlying command: env assignments, path-qualified binaries,
// wrapper flags with or without a value, shell -c payloads, cmd /c, busybox
// applets and xargs. This is a heuristic guard against accidents, not a shell
// parser. Known blind spots, deliberately not handled: `;`/`&&`/`|` chains
// (only the leading command is judged), Windows backslash-prefixed paths, and
// nesting deeper than three shell layers.
func destructiveCommand(text string, depth int) bool {
	if depth > 3 {
		return false
	}
	cmd, args := splitCommand(text)
	switch cmd {
	case "rm":
		return recursiveRootRemove(args)
	case "del":
		return rootDriveDelete(args)
	case "chmod":
		return rootWideChmod(args)
	case "sh", "bash", "zsh", "ksh", "dash", "ash", "pwsh", "powershell":
		if payload, ok := shellPayload(args); ok {
			return destructiveCommand(payload, depth+1)
		}
	case "cmd":
		if payload, ok := cmdPayload(args); ok {
			return destructiveCommand(payload, depth+1)
		}
	}
	return false
}

// splitCommand returns the basename of the real command and its arguments
// after stripping env assignments and wrapper programs.
func splitCommand(text string) (string, []string) {
	fields := strings.Fields(text)
	i := 0
	for i < len(fields) {
		if isEnvAssignment(fields[i]) {
			i++
			continue
		}
		base := commandBase(fields[i])
		if isWrapperCommand(base) {
			i++
			i = skipWrapperOptions(base, fields, i)
			continue
		}
		return base, fields[i+1:]
	}
	return "", nil
}

func commandBase(token string) string {
	token = strings.TrimPrefix(token, `\`)
	token = strings.TrimPrefix(token, "./")
	return strings.TrimSuffix(path.Base(token), ".exe")
}

func isEnvAssignment(token string) bool {
	return !strings.HasPrefix(token, "-") && strings.Contains(token, "=")
}

func isWrapperCommand(name string) bool {
	switch name {
	case "sudo", "doas", "env", "nohup", "command", "exec", "time", "nice", "stdbuf", "xargs", "busybox":
		return true
	}
	return false
}

// wrapperValueFlags lists the options that consume the following token, per
// wrapper. Keys are lowercase because normalizeCommand lowercases the whole
// command; without this, `sudo -n rm` would treat `rm` as the value of -n.
var wrapperValueFlags = map[string]map[string]bool{
	"sudo":   {"-u": true, "-g": true, "-d": true, "-c": true, "-p": true, "-r": true, "-t": true, "--user": true, "--group": true, "--chdir": true, "--prompt": true, "--role": true, "--type": true, "--other-user": true, "--close-from": true},
	"doas":   {"-u": true, "-c": true},
	"nice":   {"-n": true, "--adjustment": true},
	"stdbuf": {"-i": true, "-o": true, "-e": true},
	"env":    {"-u": true, "--unset": true, "-c": true, "--chdir": true, "-s": true, "--split-string": true},
	"time":   {"-f": true, "--format": true, "-o": true, "--output": true},
	"xargs":  {"-i": true, "-n": true, "-p": true, "-s": true, "-l": true, "-d": true, "-e": true, "-a": true},
}

func skipWrapperOptions(wrapper string, fields []string, i int) int {
	valueFlags := wrapperValueFlags[wrapper]
	for i < len(fields) {
		if isEnvAssignment(fields[i]) {
			i++
			continue
		}
		if !strings.HasPrefix(fields[i], "-") {
			return i
		}
		if valueFlags[fields[i]] && i+1 < len(fields) {
			i += 2
			continue
		}
		i++
	}
	return i
}

// shellPayload returns the command string passed to a shell via -c/-command.
func shellPayload(args []string) (string, bool) {
	for i, arg := range args {
		if arg == "-c" || arg == "-command" || arg == "--command" ||
			(strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "c")) {
			if i+1 < len(args) {
				return strings.Join(args[i+1:], " "), true
			}
		}
	}
	return "", false
}

// cmdPayload returns the command string passed to cmd.exe via /c.
func cmdPayload(args []string) (string, bool) {
	for i, arg := range args {
		if arg == "/c" || arg == "-c" {
			if i+1 < len(args) {
				return strings.Join(args[i+1:], " "), true
			}
		}
	}
	return "", false
}

// recursiveRootRemove catches `rm -rf /` in any flag order, including
// `--no-preserve-root`.
func recursiveRootRemove(args []string) bool {
	recursive := false
	root := false
	for _, field := range args {
		if field == "--recursive" {
			recursive = true
			continue
		}
		if len(field) > 1 && field[0] == '-' && field[1] != '-' && field != "--" {
			if strings.ContainsAny(field, "rR") {
				recursive = true
			}
		}
		switch field {
		case "/", "/*", "~", "~/", "--no-preserve-root":
			root = true
		}
	}
	return recursive && root
}

// rootWideChmod catches `chmod 777 /` (or `~`) without matching a normal
// directory like /var/www/html.
func rootWideChmod(args []string) bool {
	wide := false
	root := false
	for _, field := range args {
		switch field {
		case "777", "a+rwx", "ugo+rwx":
			wide = true
		case "/", "/*", "~", "~/":
			root = true
		}
	}
	return wide && root
}

// rootDriveDelete catches `del /s /q c:\` only when the target is the drive
// root, not a subdirectory like `c:\build`. cmd.exe also accepts forward
// slashes.
func rootDriveDelete(args []string) bool {
	for _, field := range args {
		target := strings.TrimRight(field, `\/*`)
		if len(target) == 2 && target[1] == ':' && target[0] >= 'a' && target[0] <= 'z' {
			return true
		}
	}
	return false
}

// normalizeCommand lowercases a shell command and removes the surface
// differences that must not change its meaning: quoting, repeated whitespace
// and spaces around `=`. Backslashes are kept because Windows paths use them
// (`c:\` is not the same target as `c:`).
func normalizeCommand(command string) string {
	var b strings.Builder
	b.Grow(len(command))
	for _, r := range strings.ToLower(command) {
		switch r {
		case '"', '\'', '`':
			continue
		case '\n', '\r', '\t':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	text := strings.Join(strings.Fields(b.String()), " ")
	text = strings.ReplaceAll(text, " =", "=")
	text = strings.ReplaceAll(text, "= ", "=")
	return text
}

// decodeArguments flattens a tool call's JSON arguments into text so deny
// constraints match the values the tool will actually use, not the escaped
// JSON spelling.
func decodeArguments(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return string(raw)
	}
	var parts []string
	flattenArguments(value, "", &parts)
	return strings.Join(parts, " ")
}

func flattenArguments(value any, key string, parts *[]string) {
	switch typed := value.(type) {
	case map[string]any:
		for name, child := range typed {
			flattenArguments(child, name, parts)
		}
	case []any:
		for _, child := range typed {
			flattenArguments(child, key, parts)
		}
	case string:
		if typed != "" {
			*parts = append(*parts, typed)
		}
	case float64:
		*parts = append(*parts, fmt.Sprint(typed))
	case bool:
		*parts = append(*parts, fmt.Sprint(typed))
	}
}

func extractCommand(toolName string, raw json.RawMessage) string {
	if toolName != "shell" {
		return ""
	}
	var args struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(raw, &args)
	return args.Command
}

func (e *Engine) audit(runID, taskID, tool, action, reason, command string) {
	_ = e.Store.AddAudit(store.AuditEntry{
		RunID: runID, TaskID: taskID, Tool: tool, Action: action, Reason: reason, Command: command,
	})
}

var _ agent.Gate = (*Engine)(nil)

// String renders a short description for diagnostics.
func (e *Engine) String() string {
	return "policy(automatic: deny-constraints + destructive-block)"
}
