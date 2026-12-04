package server

import (
	"fmt"
	"strings"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/mcp"
	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/tool"
)

// WorkerToolAllowlist is the tool surface a timeline worker gets: local
// execution, files, HTTP and every configured MCP tool. Legacy graph, report,
// board, skill and knowledge tools are not part of the timeline agent.
var WorkerToolAllowlist = []string{
	"shell", "read_file", "read_image", "write_file", "edit_file", "list_dir", "grep", "http_request",
	"mcp__*",
}

// ProjectContext injects the run origin and the shared project scope.
func ProjectContext(st *store.Store, run store.Run) string {
	var b strings.Builder
	if run.Scope != "" {
		fmt.Fprintf(&b, "\n\n【Run 起点】%s\n", run.Scope)
	}
	if st == nil || run.ProjectID == "" {
		return b.String()
	}
	project, err := st.GetProject(run.ProjectID)
	if err != nil {
		return b.String()
	}
	fmt.Fprintf(&b, "\n\n【项目】%s（%s）\n", project.Name, project.NKey)
	if project.Description != "" {
		fmt.Fprintf(&b, "【项目说明】%s\n", project.Description)
	}
	if project.Authorization != "" {
		fmt.Fprintf(&b, "【项目授权】%s\n", project.Authorization)
	}
	if project.Scope != "" {
		fmt.Fprintf(&b, "【项目范围】%s\n", project.Scope)
	}
	return b.String()
}

// WorkerPrompt builds the extra context a timeline worker gets on top of its
// fixed system prompt: the run origin and project scope.
func WorkerPrompt(st *store.Store, run store.Run) string {
	return ProjectContext(st, run)
}

// WorkerTools builds the tool registry for one timeline worker assignment.
func WorkerTools(cfg config.Config, mcpMgr *mcp.Manager) *tool.Registry {
	env := tool.Env{Workspace: cfg.Workspace}
	if mcpMgr != nil {
		env.MCP = mcpAdapter{mcpMgr}
	}
	return tool.Build(env).Filter(WorkerToolAllowlist)
}
