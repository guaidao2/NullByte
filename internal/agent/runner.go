// Package agent implements the model-facing runner and the per-run loop.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/tool"
)

// EventToolCall is the wire form of a tool call carried on an assistant event.
// Arguments are kept as a string so a truncated/invalid stream chunk cannot
// make the whole SSE frame fail to marshal.
type EventToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}

// Event is one observable step emitted during a turn.
type Event struct {
	Kind      string          `json:"kind"`
	Tool      string          `json:"tool,omitempty"`
	Summary   string          `json:"summary,omitempty"`
	Detail    string          `json:"detail,omitempty"`
	TaskID    string          `json:"taskId,omitempty"`
	MessageID string          `json:"messageId,omitempty"`
	Reasoning string          `json:"reasoning,omitempty"`
	ToolCalls []EventToolCall `json:"toolCalls,omitempty"`
}

// Sink receives runner events tagged with their run.
type Sink interface {
	Emit(runID string, ev Event)
}

// SinkFunc adapts a function to Sink.
type SinkFunc func(runID string, ev Event)

// Emit calls the function.
func (f SinkFunc) Emit(runID string, ev Event) { f(runID, ev) }

// Decision is the policy verdict for one tool call.
type Decision struct {
	Allowed bool
	Reason  string
}

// Gate authorizes tool calls. Implementations may block waiting for a human.
type Gate interface {
	Authorize(ctx context.Context, run store.Run, taskID string, call llm.ToolCall) (Decision, error)
}

// AllowAll permits every tool call.
type AllowAll struct{}

// Authorize always allows.
func (AllowAll) Authorize(context.Context, store.Run, string, llm.ToolCall) (Decision, error) {
	return Decision{Allowed: true}, nil
}

// Executor exposes the tools available to one agent.
type Executor interface {
	Specs() []llm.ToolSpec
	Execute(ctx context.Context, call llm.ToolCall) (string, error)
}

// ImageExecutor is an optional executor that can attach images to a tool
// result. Providers receive them as a following user image message.
type ImageExecutor interface {
	ExecuteWithImages(ctx context.Context, call llm.ToolCall) (string, []llm.Image, error)
}

// Runner runs the provider/tool conversation loop.
type Runner struct {
	Provider      llm.Provider
	Model         string
	Executor      Executor
	Gate          Gate
	Store         *store.Store
	SessionID     string
	RunID         string
	TaskID        string
	MaxIterations int
	MaxToolChars  int
	// SoftDeadline switches the loop to wrap-up mode once reached: only
	// WrapUpAllowedTools are advertised/executed and a wrap-up user message is
	// injected. Zero disables wrap-up. An already-started call is allowed to
	// finish; only hard timeout/cancel interrupts it.
	SoftDeadline       time.Time
	WrapUpMessage      string
	WrapUpAllowedTools []string
	// ContextWindow and CompactKeep control transcript compaction. Zero means
	// a 1M-token budget and 16 recent messages.
	ContextWindow int
	CompactKeep   int
	Sink          Sink
	// Archive is the optional forensic raw-session sink. Nil disables it
	// completely: no record is built and no file is opened.
	Archive Archive
	// ArchiveSource labels the records ("planner" or "worker"); empty falls
	// back to the task id.
	ArchiveSource string
}

// TurnRequest is one user-visible turn.
type TurnRequest struct {
	System         string
	Messages       []llm.Message
	MaxTokens      int
	Temperature    float64
	TemperatureSet bool
	Inject         func() []llm.Message
}

// TurnResult summarizes a turn.
type TurnResult struct {
	Content    string
	Iterations int
	ToolCalls  int
	StopReason string // final|max_iterations|interrupted|error
}

// Run executes the model/tool loop until a final answer, the iteration limit, or
// context cancellation.
func (r *Runner) Run(ctx context.Context, req TurnRequest) (TurnResult, error) {
	if r.Provider == nil {
		return TurnResult{}, fmt.Errorf("no LLM provider configured")
	}
	maxIter := r.MaxIterations
	if maxIter < 0 {
		maxIter = 0
	}
	maxChars := r.MaxToolChars
	if maxChars <= 0 {
		maxChars = 24000
	}
	msgs := append([]llm.Message(nil), req.Messages...)
	var specs []llm.ToolSpec
	if r.Executor != nil {
		specs = r.Executor.Specs()
	}
	result := TurnResult{}
	wrapUp := false
	activateWrapUp := func() {
		if wrapUp {
			return
		}
		wrapUp = true
		if len(r.WrapUpAllowedTools) > 0 {
			specs = filterToolSpecs(specs, r.WrapUpAllowedTools)
		}
		if msg := strings.TrimSpace(r.WrapUpMessage); msg != "" {
			wrapped := llm.Message{Role: "user", Content: msg}
			msgs = append(msgs, wrapped)
			r.persist(wrapped)
		}
		r.emit(Event{Kind: "notice", Summary: "时间预算已到，进入收尾"})
	}

	for i := 0; maxIter == 0 || i < maxIter; i++ {
		if err := ctx.Err(); err != nil {
			result.StopReason = "interrupted"
			return result, err
		}
		if req.Inject != nil {
			if extra := req.Inject(); len(extra) > 0 {
				msgs = append(msgs, extra...)
			}
		}
		if compacted, changed := compactMessagesWithArchive(ctx, r.Provider, r.Model, msgs, r.ContextWindow, r.CompactKeep, false, r.Archive, r.archiveSource(), req.Temperature, req.TemperatureSet); changed {
			msgs = compacted
			r.emit(Event{Kind: "context_compaction", Summary: "较早上下文已压缩"})
		}
		if !wrapUp && !r.SoftDeadline.IsZero() && !time.Now().Before(r.SoftDeadline) {
			activateWrapUp()
		}
		maxTokens := req.MaxTokens
		if capper, ok := r.Provider.(interface{ OutputCap() int }); ok {
			if cap := capper.OutputCap(); cap > 0 {
				maxTokens = cap
			}
		}
		llmReq := llm.Request{
			Model:          r.Model,
			System:         req.System,
			Messages:       msgs,
			Tools:          specs,
			MaxTokens:      maxTokens,
			Temperature:    req.Temperature,
			TemperatureSet: req.TemperatureSet,
		}
		var resp llm.Response
		var err error
		for attempt := 0; attempt < 2; attempt++ {
			resp, err = r.callOnce(ctx, llmReq)
			if r.Archive != nil {
				detail := map[string]any{"attempt": attempt + 1}
				if err != nil {
					detail["error"] = err.Error()
				} else {
					detail["ok"] = true
				}
				r.Archive.Status(r.archiveSource(), "llm_attempt", detail)
			}
			if err == nil {
				break
			}
			if attempt == 0 && isContextOverflow(err) {
				if compacted, changed := compactMessagesWithArchive(ctx, r.Provider, r.Model, msgs, r.ContextWindow, r.CompactKeep, true, r.Archive, r.archiveSource(), req.Temperature, req.TemperatureSet); changed {
					msgs = compacted
					llmReq.Messages = msgs
					r.emit(Event{Kind: "context_compaction", Summary: "模型报告上下文超限，已压缩后重试"})
					continue
				}
			}
			break
		}
		if err != nil {
			r.emit(Event{Kind: "error", Summary: "模型调用失败", Detail: err.Error()})
			result.StopReason = "error"
			return result, err
		}
		result.Iterations = i + 1
		assistant := llm.Message{Role: "assistant", Content: resp.Content, Reasoning: resp.Reasoning, ReasoningSignature: resp.ReasoningSignature, ToolCalls: resp.ToolCalls}
		msgs = append(msgs, assistant)
		saved := r.persist(assistant)
		if resp.Content != "" || resp.Reasoning != "" || len(resp.ToolCalls) > 0 {
			summary := Short(resp.Content, 240)
			if summary == "" {
				if len(resp.ToolCalls) > 0 {
					summary = "工具调用"
				} else {
					summary = "思考完成"
				}
			}
			eventCalls := make([]EventToolCall, 0, len(resp.ToolCalls))
			for _, call := range resp.ToolCalls {
				eventCalls = append(eventCalls, EventToolCall{
					ID: call.ID, Name: call.Name, Arguments: string(call.Arguments),
				})
			}
			r.emit(Event{Kind: "assistant", Summary: summary, Detail: resp.Content, Reasoning: resp.Reasoning, MessageID: saved.ID, ToolCalls: eventCalls})
		}
		if len(resp.ToolCalls) == 0 {
			result.Content = resp.Content
			result.StopReason = "final"
			return result, nil
		}
		var batchImages []llm.Image
		for idx, call := range resp.ToolCalls {
			result.ToolCalls++
			if ctx.Err() != nil {
				// Every tool_call in the assistant message needs a matching tool
				// result, otherwise the next provider call gets an invalid history.
				for _, remaining := range resp.ToolCalls[idx:] {
					msg := llm.Message{
						Role: "tool", ToolCallID: remaining.ID, Name: remaining.Name,
						Content: "cancelled: user interrupted",
					}
					msgs = append(msgs, msg)
					r.persist(msg)
				}
				result.StopReason = "interrupted"
				return result, ctx.Err()
			}
			var out string
			var images []llm.Image
			if wrapUp && !toolAllowed(call.Name, r.WrapUpAllowedTools) {
				out = "rejected: time budget is over; only task_result/read_subtimeline/timeline/team_post are available. Submit the final result now."
			} else {
				out, images = r.execute(ctx, call)
			}
			out = Truncate(out, maxChars)
			toolMsg := llm.Message{Role: "tool", ToolCallID: call.ID, Name: call.Name, Content: out}
			msgs = append(msgs, toolMsg)
			r.persist(toolMsg)
			batchImages = append(batchImages, images...)
		}
		// All tool results must stay contiguous after tool_calls. Attach every
		// image from this batch in one following user message.
		if len(batchImages) > 0 {
			imageMsg := llm.Message{
				Role: "user", Content: "Images returned by tools in this batch",
				Images: batchImages,
			}
			msgs = append(msgs, imageMsg)
			r.persist(imageMsg)
		}
	}
	result.StopReason = "max_iterations"
	r.emit(Event{Kind: "notice", Summary: "达到本 assignment 的迭代上限，收束并提交结果"})
	return result, nil
}

func filterToolSpecs(specs []llm.ToolSpec, allowed []string) []llm.ToolSpec {
	set := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		set[name] = true
	}
	out := make([]llm.ToolSpec, 0, len(specs))
	for _, spec := range specs {
		if set[spec.Name] {
			out = append(out, spec)
		}
	}
	return out
}

func toolAllowed(name string, allowed []string) bool {
	for _, candidate := range allowed {
		if candidate == name {
			return true
		}
	}
	return false
}

func (r *Runner) callOnce(ctx context.Context, req llm.Request) (llm.Response, error) {
	started := time.Now()
	var resp llm.Response
	var err error
	if streamer, ok := r.Provider.(llm.ReasoningStreamProvider); ok {
		resp, err = streamer.ChatStreamWithReasoning(ctx, req,
			func(delta string) {
				r.emit(Event{Kind: "assistant_delta", Detail: delta})
			},
			func(delta string) {
				r.emit(Event{Kind: "assistant_reasoning_delta", Detail: delta})
			})
	} else if streamer, ok := r.Provider.(llm.StreamProvider); ok {
		resp, err = streamer.ChatStream(ctx, req, func(delta string) {
			r.emit(Event{Kind: "assistant_delta", Detail: delta})
		})
	} else {
		resp, err = r.Provider.Chat(ctx, req)
	}
	if r.Archive != nil {
		r.Archive.LLM(r.archiveSource(), req, resp, err, time.Since(started))
	}
	return resp, err
}

// archiveSource labels archive records; the runner's TaskID is a safe fallback.
func (r *Runner) archiveSource() string {
	if strings.TrimSpace(r.ArchiveSource) != "" {
		return r.ArchiveSource
	}
	if strings.TrimSpace(r.TaskID) != "" {
		return r.TaskID
	}
	return "agent"
}

func isContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, marker := range []string{
		"context length", "context window", "maximum context", "too many tokens",
		"prompt is too long", "input is too long", "reduce the length", "token limit",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func (r *Runner) execute(ctx context.Context, call llm.ToolCall) (string, []llm.Image) {
	args := string(call.Arguments)
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	r.emit(Event{Kind: "tool_call", Tool: call.Name, Summary: Short(args, 240), Detail: args})
	if r.Archive != nil {
		r.Archive.ToolCall(r.archiveSource(), call.Name, args)
	}
	started := time.Now()
	// Capture the structured shell result for the archive without stealing it
	// from the worker executor, which installs its own observer on the same
	// context to build the subtimeline event.
	var shell *tool.ShellResult
	callCtx := tool.ChainShellObserver(ctx, func(result tool.ShellResult) {
		copied := result
		shell = &copied
	})
	var truncations []tool.TruncationInfo
	callCtx = tool.ChainTruncationObserver(callCtx, func(info tool.TruncationInfo) {
		truncations = append(truncations, info)
	})
	if r.Archive != nil {
		// A forensic run keeps the full pre-truncation shell streams; the
		// archive converts them into hash-addressed .raw files.
		callCtx = tool.WithRawShellCapture(callCtx)
	}
	out, images, err := r.executeCall(callCtx, call)
	if err != nil {
		out = "tool error: " + err.Error()
		images = nil
	}
	r.emit(Event{Kind: "tool_result", Tool: call.Name, Summary: Short(out, 240), Detail: out})
	if r.Archive != nil {
		if detailed, ok := r.Archive.(DetailedArchive); ok {
			detailed.ToolResultDetailed(r.archiveSource(), call.Name, out, shell, truncations, err, time.Since(started))
		} else {
			r.Archive.ToolResult(r.archiveSource(), call.Name, out, shell, err, time.Since(started))
		}
	}
	return out, images
}

// executeCall applies the gate and runs the executor, returning the raw error
// so the caller can archive it verbatim.
func (r *Runner) executeCall(ctx context.Context, call llm.ToolCall) (string, []llm.Image, error) {
	if r.Gate != nil {
		if r.Store == nil {
			return "tool error: policy gate requires a store", nil, nil
		}
		run, err := r.Store.GetRun(r.RunID)
		if err != nil {
			return "tool call denied: cannot resolve run", nil, nil
		}
		decision, err := r.Gate.Authorize(ctx, run, r.TaskID, call)
		if err != nil {
			return "tool error: " + err.Error(), nil, nil
		}
		if !decision.Allowed {
			reason := decision.Reason
			if reason == "" {
				reason = "denied by policy"
			}
			r.emit(Event{Kind: "tool_blocked", Tool: call.Name, Summary: reason})
			return "tool call denied: " + reason, nil, nil
		}
	}
	if r.Executor == nil {
		return "tool error: no executor", nil, nil
	}
	if rich, ok := r.Executor.(ImageExecutor); ok {
		return rich.ExecuteWithImages(ctx, call)
	}
	out, err := r.Executor.Execute(ctx, call)
	return out, nil, err
}

func (r *Runner) persist(m llm.Message) store.Message {
	if r.Store == nil || r.SessionID == "" {
		return store.Message{}
	}
	var calls json.RawMessage
	if len(m.ToolCalls) > 0 {
		calls, _ = json.Marshal(m.ToolCalls)
	}
	saved, err := r.Store.AddMessage(store.Message{
		SessionID:          r.SessionID,
		RunID:              r.RunID,
		Role:               m.Role,
		Content:            m.Content,
		Reasoning:          m.Reasoning,
		ReasoningSignature: m.ReasoningSignature,
		ToolCalls:          calls,
		ToolCallID:         m.ToolCallID,
		Name:               m.Name,
		Visible:            true,
	})
	if err != nil {
		log.Printf("runner: persist %s message: %v", m.Role, err)
		return store.Message{}
	}
	return saved
}

func (r *Runner) emit(ev Event) {
	ev.TaskID = r.TaskID
	if r.Store != nil && r.RunID != "" && ev.Kind != "assistant_delta" && ev.Kind != "assistant_reasoning_delta" {
		_, _ = r.Store.AddEvent(store.Event{
			RunID: r.RunID, TaskID: r.TaskID, Kind: ev.Kind, Tool: ev.Tool,
			Summary: ev.Summary, Detail: Short(ev.Detail, 4000),
		})
	}
	if r.Sink != nil {
		r.Sink.Emit(r.RunID, ev)
	}
}

// Short trims a string to n runes for display.
func Short(s string, n int) string {
	s = strings.TrimSpace(s)
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

// Truncate limits a tool result while preserving head and tail.
func Truncate(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	head := n * 2 / 3
	tail := n - head - 40
	if tail < 0 {
		tail = 0
	}
	if head >= len(s) {
		return s[:n]
	}
	out := s[:head] + "\n…(tool output truncated)…\n"
	if tail > 0 && len(s)-tail > head {
		out += s[len(s)-tail:]
	}
	return out
}
