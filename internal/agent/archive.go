package agent

import (
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/tool"
)

// Archive is an optional, write-only forensic sink. When a run opts into the
// raw session archive, the runner hands it the complete model request/response
// and every tool call/result, unredacted and untruncated. Nothing ever reads it
// back: it is a forensic artifact, not part of the planner's or worker's
// context, and the database remains the only source of truth for the agent.
//
// A nil Archive means "archive disabled": no record is built and no file is
// opened.
type Archive interface {
	// LLM records one complete model call, including reasoning when present.
	LLM(source string, req llm.Request, resp llm.Response, callErr error, duration time.Duration)
	// ToolCall records the model-requested invocation with its full arguments.
	ToolCall(source, name, arguments string)
	// ToolResult records the complete output plus, for shell calls, the raw
	// exit code and stdout/stderr. callErr is the executor error, if any.
	ToolResult(source, name, output string, shell *tool.ShellResult, callErr error, duration time.Duration)
	// Status records one lifecycle marker (started/finished and timing).
	Status(source, status string, detail map[string]any)
}

// DetailedArchive is implemented by archives that can also record the
// model-facing caps a tool applied (read_file window, grep match cap, ...).
// Runner prefers it when present and falls back to Archive otherwise.
type DetailedArchive interface {
	ToolResultDetailed(source, name, output string, shell *tool.ShellResult, truncations []tool.TruncationInfo, callErr error, duration time.Duration)
}
