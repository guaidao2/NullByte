package timeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/guaidao2/nullbyte/internal/llm"
)

const (
	concludeQueryMax   = 50
	concludeQueryChars = 16000
)

func concludeTimelineToolSpec() llm.ToolSpec {
	params := `{
		"type":"object",
		"properties":{
			"what":{"type":"string","enum":["events","findings","evidence","subevents"],"description":"Which read-only collection to query."},
			"limit":{"type":"integer","minimum":1,"maximum":50},
			"offset":{"type":"integer","minimum":0,"maximum":1000},
			"kind":{"type":"string","description":"Optional kind filter for events/findings."},
			"actor":{"type":"string","description":"Optional actor filter for events."},
			"after_seq":{"type":"integer","description":"Only events with seq greater than this."},
			"id":{"type":"string","description":"Evidence event id for what=evidence."}
		},
		"required":["what"]
	}`
	return llm.ToolSpec{
		Name: "timeline_query",
		Description: "Read-only view of this run's timeline: events, findings, evidence bodies, and the current " +
			"assignment's tool subevents. Use it to inspect observations beyond the bounded digest. It cannot write, " +
			"run shell/HTTP, or claim work.",
		Parameters: json.RawMessage(params),
	}
}

type concludeQueryArgs struct {
	What     string `json:"what"`
	Limit    int    `json:"limit"`
	Offset   int    `json:"offset"`
	Kind     string `json:"kind"`
	Actor    string `json:"actor"`
	AfterSeq int64  `json:"after_seq"`
	ID       string `json:"id"`
}

func (w *AgentWorker) concludeTimelineQuery(ctx context.Context, input WorkerInput, raw json.RawMessage) string {
	runID := strings.TrimSpace(input.Goal.RunID)
	if runID == "" {
		runID = strings.TrimSpace(input.Assignment.RunID)
	}
	if runID == "" || w.TimelineStore == nil {
		return "error: timeline is not available in this conclusion"
	}
	var args concludeQueryArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "error: invalid arguments: " + err.Error()
	}
	args.What = strings.ToLower(strings.TrimSpace(args.What))
	if args.Limit <= 0 {
		args.Limit = 20
	}
	if args.Limit > concludeQueryMax {
		args.Limit = concludeQueryMax
	}
	if args.Offset < 0 {
		args.Offset = 0
	}
	if args.Offset > 1000 {
		args.Offset = 1000
	}
	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	switch args.What {
	case "events":
		events, err := w.TimelineStore.List(ctx, runID, Filter{
			Kinds: kindList(kind), Actor: strings.TrimSpace(args.Actor), Limit: 500,
		})
		if err != nil {
			return "error: " + err.Error()
		}
		filtered := make([]Event, 0, len(events))
		for _, event := range events {
			if args.AfterSeq > 0 && event.Seq <= args.AfterSeq {
				continue
			}
			filtered = append(filtered, event)
		}
		page := pageSlice(filtered, args.Offset, args.Limit)
		for i := range page {
			page[i].Body = clipText(page[i].Body, 1200)
		}
		return marshalQueryResult(page)
	case "findings":
		findings, err := w.TimelineStore.Findings(ctx, runID, 0)
		if err != nil {
			return "error: " + err.Error()
		}
		if kind != "" {
			filtered := findings[:0]
			for _, finding := range findings {
				if strings.EqualFold(finding.Kind, kind) {
					filtered = append(filtered, finding)
				}
			}
			findings = filtered
		}
		page := pageSlice(findings, args.Offset, args.Limit)
		for i := range page {
			page[i].Detail = clipText(page[i].Detail, 1200)
			page[i].Body = clipText(page[i].Body, 1200)
		}
		return marshalQueryResult(page)
	case "evidence":
		id := strings.TrimSpace(args.ID)
		if id == "" {
			return "error: id is required for what=evidence"
		}
		event, err := w.TimelineStore.EventByID(ctx, runID, id)
		if err != nil {
			return "error: " + err.Error()
		}
		if event.Kind != EventEvidence {
			return "error: id does not name an evidence event"
		}
		event.Body = clipText(event.Body, 4000)
		return marshalQueryResult(event)
	case "subevents":
		// Never trust a model-supplied assignment id: the conclusion may only
		// read the assignment it is summarizing.
		events, err := w.TimelineStore.SubEvents(ctx, runID, input.Assignment.ID, DefaultSubEventRetention)
		if err != nil {
			return "error: " + err.Error()
		}
		page := pageSlice(events, args.Offset, args.Limit)
		return marshalQueryResult(page)
	default:
		return "error: what must be events|findings|evidence|subevents"
	}
}

func kindList(kind string) []string {
	if kind == "" {
		return nil
	}
	return []string{kind}
}

func pageSlice[T any](items []T, offset, limit int) []T {
	if offset >= len(items) {
		return []T{}
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	return items[offset:end]
}

func marshalQueryResult(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return "error: encode result: " + err.Error()
	}
	return clipText(string(raw), concludeQueryChars)
}

// concludeWithTimelineTool runs a bounded read-only tool loop. It only exposes
// timeline_query; any other tool name is rejected without execution.
func (w *AgentWorker) concludeWithTimelineTool(ctx context.Context, input WorkerInput, prompt string) (WorkerResult, error) {
	settings := w.settings()
	req := llm.Request{
		Model: w.Model, System: workerConcludeSystem,
		Messages:         []llm.Message{{Role: "user", Content: prompt}},
		Tools:            []llm.ToolSpec{concludeTimelineToolSpec()},
		MaxTokens:        settings.MaxTokens,
		Temperature:      settings.Temperature,
		TemperatureSet:   settings.TemperatureSet,
		DisableReasoning: true,
	}
	for round := 0; ; round++ {
		if w.ConcludeSteps > 0 && round >= w.ConcludeSteps {
			// The cap is a tool-round budget, not a hard failure: make one final
			// tool-less call so the model still produces its JSON summary. Count
			// one provider response with any number of tool calls as one round.
			req.Tools = nil
			resp, err := w.chatOnce(ctx, req)
			if err != nil {
				return WorkerResult{}, err
			}
			return parseConcludeResult(w, ctx, input, resp.Content)
		}
		resp, err := w.chatOnce(ctx, req)
		if err != nil {
			return WorkerResult{}, err
		}
		if len(resp.ToolCalls) == 0 {
			return parseConcludeResult(w, ctx, input, resp.Content)
		}
		req.Messages = append(req.Messages, llm.Message{
			Role: "assistant", Content: resp.Content,
			Reasoning: resp.Reasoning, ReasoningSignature: resp.ReasoningSignature,
			ToolCalls: resp.ToolCalls,
		})
		for _, call := range resp.ToolCalls {
			out := ""
			if call.Name != "timeline_query" {
				out = "error: unknown tool; only timeline_query is available"
			} else {
				out = w.concludeTimelineQuery(ctx, input, call.Arguments)
			}
			req.Messages = append(req.Messages, llm.Message{
				Role: "tool", ToolCallID: call.ID, Name: call.Name, Content: out,
			})
		}
	}
}

func parseConcludeResult(w *AgentWorker, ctx context.Context, input WorkerInput, content string) (WorkerResult, error) {
	result, parseErr := ParseWorkerResult(content)
	if parseErr != nil {
		repaired, repairErr := w.repairResult(ctx, input, "", content, parseErr)
		if repairErr != nil {
			return WorkerResult{}, fmt.Errorf("timeline: conclude result JSON invalid: %w", parseErr)
		}
		result = repaired
	}
	result.Evidence = nil
	result.Done = false
	filtered := make([]WorkerFinding, 0, len(result.Findings))
	for _, finding := range result.Findings {
		switch strings.ToLower(strings.TrimSpace(finding.Kind)) {
		case FindingAsset, FindingLead, FindingNegative, FindingCorrection:
			filtered = append(filtered, finding)
		}
	}
	result.Findings = filtered
	if !workerResultMeaningful(result) {
		return WorkerResult{}, fmt.Errorf("timeline: conclude produced no note or usable finding")
	}
	return result, nil
}
