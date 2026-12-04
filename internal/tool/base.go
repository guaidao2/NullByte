// Package tool implements the tools available to agents.
package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/guaidao2/nullbyte/internal/llm"
)

// Func executes one tool call and returns text for the model.
type Func func(ctx context.Context, args []byte) (string, error)

// ImageFunc executes a tool that may return image attachments in addition to
// text. Tools that do not implement it fall back to Func.
type ImageFunc func(ctx context.Context, args []byte) (string, []llm.Image, error)

// Spec describes one tool.
type Spec struct {
	Name        string
	Description string
	Parameters  json.RawMessage
	ReadOnly    bool
	Dangerous   bool
	Fn          Func
	ImageFn     ImageFunc
}

// Registry is an ordered tool set.
type Registry struct {
	specs  []Spec
	byName map[string]Spec
}

// NewRegistry builds a registry.
func NewRegistry(specs []Spec) *Registry {
	r := &Registry{byName: map[string]Spec{}}
	for _, s := range specs {
		if s.Name == "" || s.Fn == nil {
			continue
		}
		if _, exists := r.byName[s.Name]; exists {
			continue
		}
		r.specs = append(r.specs, s)
		r.byName[s.Name] = s
	}
	return r
}

// Specs returns provider-facing tool specs.
func (r *Registry) Specs() []llm.ToolSpec {
	out := make([]llm.ToolSpec, 0, len(r.specs))
	for _, s := range r.specs {
		out = append(out, llm.ToolSpec{Name: s.Name, Description: s.Description, Parameters: s.Parameters})
	}
	return out
}

// Names lists registered tool names.
func (r *Registry) Names() []string {
	out := make([]string, 0, len(r.specs))
	for _, s := range r.specs {
		out = append(out, s.Name)
	}
	sort.Strings(out)
	return out
}

// Execute runs one tool call.
func (r *Registry) Execute(ctx context.Context, call llm.ToolCall) (string, error) {
	out, _, err := r.ExecuteWithImages(ctx, call)
	return out, err
}

// ExecuteWithImages runs one tool call and returns image attachments for
// multimodal providers. It falls back to the plain text function.
func (r *Registry) ExecuteWithImages(ctx context.Context, call llm.ToolCall) (string, []llm.Image, error) {
	s, ok := r.byName[call.Name]
	if !ok {
		return "", nil, fmt.Errorf("unknown tool %q", call.Name)
	}
	args := call.Arguments
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if s.ImageFn != nil {
		return s.ImageFn(ctx, args)
	}
	out, err := s.Fn(ctx, args)
	return out, nil, err
}

// Filter returns a registry restricted to the allowed names. An empty list
// returns the registry unchanged; "mcp__*" allows every MCP tool.
func (r *Registry) Filter(allowed []string) *Registry {
	if len(allowed) == 0 {
		return r
	}
	want := map[string]bool{}
	allMCP := false
	for _, n := range allowed {
		if n == "mcp__*" {
			allMCP = true
			continue
		}
		want[n] = true
	}
	var specs []Spec
	for _, s := range r.specs {
		if want[s.Name] || (allMCP && strings.HasPrefix(s.Name, "mcp__")) {
			specs = append(specs, s)
		}
	}
	return NewRegistry(specs)
}

// Env is the execution context handed to tools. The timeline agent only needs
// a workspace for files/shell and an optional MCP provider.
type Env struct {
	Workspace string
	MCP       MCPProvider
}

// MCPProvider exposes configured MCP servers.
type MCPProvider interface {
	Tools() []MCPTool
	Call(ctx context.Context, server, tool string, args json.RawMessage) (string, error)
}

// MCPTool is one remote MCP tool.
type MCPTool struct {
	Server      string
	Name        string
	Description string
	Schema      json.RawMessage
}

// Build assembles the tool registry for an environment: shell, files, HTTP and
// optional MCP tools. Legacy graph/report/board/skill/knowledge tools are gone.
func Build(env Env) *Registry {
	specs := []Spec{}
	specs = append(specs, execTools(env)...)
	specs = append(specs, fileTools(env)...)
	specs = append(specs, httpTools(env)...)
	if env.MCP != nil {
		specs = append(specs, mcpTools(env)...)
	}
	return NewRegistry(specs)
}

func decodeArgs[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		return v, nil
	}
	err := json.Unmarshal(raw, &v)
	return v, err
}

func obj(props map[string]any, required ...string) json.RawMessage {
	m := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		m["required"] = required
	}
	b, _ := json.Marshal(m)
	return b
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func strEnum(desc string, values ...string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": values}
}

func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func (e Env) resolve(path string) string {
	base := strings.TrimSpace(e.Workspace)
	if base == "" {
		base = "."
	}
	base, err := filepath.Abs(base)
	if err != nil {
		return base
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return base
	}
	full := path
	if !filepath.IsAbs(full) {
		full = filepath.Join(base, full)
	}
	full = filepath.Clean(full)
	rel, err := filepath.Rel(base, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.Join(base, ".__blocked_path__")
	}
	return full
}
