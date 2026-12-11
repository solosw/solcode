package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

func childCoordinationTool(name string, input json.RawMessage) bool {
	return name == tool.AskParentToolName || name == tool.ReplyChildToolName || (name == tool.TaskToolName && tool.TaskMessageCall(input))
}

func localWorkerContextTool(name string) bool {
	switch name {
	case tool.ACPStatusToolName, tool.CompressToolName, tool.DecompressToolName, tool.SearchContextToolName:
		return true
	}
	return false
}

func (x *ToolExecutor) withParentExecutor(execute func(context.Context, ToolCall, *tool.UseContext) ToolResult) *ToolExecutor {
	x.parentExecutor = execute
	return x
}

// ExecuteChildTool executes for an authenticated child run. The caller must obtain
// cfg from its run registry, never from a worker-supplied configuration. Only the
// message identifier, read-only context snapshot, and ordering of host-known
// skill roots are accepted from the wire.
func (e *Engine) ExecuteChildTool(ctx context.Context, cfg agent.AgentConfig, call ToolCall, wireContext *tool.UseContext) ToolResult {
	fail := func(message string) ToolResult {
		return ToolResult{Content: tool.ErrorResult(message), IsError: true}
	}
	if cfg.ID == "" || cfg.RunID == "" || (cfg.Role != agent.AgentRoleTask && cfg.Role != agent.AgentRoleSub) {
		return fail("tool execution requires an authenticated child run")
	}
	if e == nil {
		return fail("host tool registry is not configured")
	}
	e = e.forRun()
	if e.config.Tools == nil {
		return fail("host tool registry is not configured")
	}
	if localWorkerContextTool(call.Name) {
		return fail("conversation context tools must execute in their owning worker")
	}
	if call.Name == tool.ModeSwitchToolName {
		return fail("child agents cannot change the host permission mode")
	}
	allowed := cfg.AllowedTools
	if cfg.AgentType != "" {
		role, err := agent.LoadRole(cfg.AgentType, cfg.ProjectWorkDir())
		if err != nil {
			return fail(fmt.Sprintf("resolve child role: %v", err))
		}
		allowed = agent.IntersectTools(allowed, role.AllowedTools)
	}
	mode := permission.ModeAuto
	if e.config.Permissions != nil {
		mode = e.config.Permissions.Mode()
	}
	uctx := &tool.UseContext{
		SessionID: string(cfg.ID), RunID: cfg.RunID, AgentID: string(cfg.ID), AgentRole: string(cfg.Role),
		WorkDir: cfg.WorkDir, ProjectDir: cfg.ProjectWorkDir(), SwarmID: cfg.SwarmID, WorkspaceMode: cfg.WorkspaceMode,
		AllowedTools: allowed, PermissionMode: string(mode),
		SkillRoots: append([]string(nil), e.config.SkillRoots...),
		TodoPath:   e.config.TodoPath, SubagentModel: e.config.SubagentModelName, FastModel: e.config.FastModelName,
		ModelContextLimit: e.modelContextResolver(),
		TextFileSystem:    e.config.TextFileSystem, TerminalRunner: e.config.TerminalRunner,
		Status: e.config.OnStatus, OnAgentProgress: e.config.OnAgentProgress,
		AskUser: e.config.OnAskUser, AskUserAutoSelect: e.config.AskUserAutoSelect,
		CaptureCheckpoint: e.config.CaptureCheckpoint, CaptureBaselineCheckpoint: e.config.CaptureBaselineCheckpoint,
		UncaptureCheckpoint: e.config.UncaptureCheckpoint, ListCheckpointPaths: e.config.ListCheckpointPaths,
	}
	if wireContext != nil {
		uctx.MessageID = wireContext.MessageID
		uctx.ParentContext = wireContext.ParentContext
		if len(wireContext.SkillRoots) > 0 {
			known := make(map[string]string, len(e.config.SkillRoots))
			for _, root := range e.config.SkillRoots {
				known[filepath.Clean(root)] = root
			}
			ordered := make([]string, 0, len(known))
			seen := make(map[string]bool, len(known))
			for _, root := range wireContext.SkillRoots {
				clean := filepath.Clean(root)
				hostRoot, ok := known[clean]
				if !filepath.IsAbs(root) || !ok {
					return fail("worker supplied an unknown skill root")
				}
				if !seen[clean] {
					ordered = append(ordered, hostRoot)
					seen[clean] = true
				}
			}
			for _, root := range e.config.SkillRoots {
				if clean := filepath.Clean(root); !seen[clean] {
					ordered = append(ordered, root)
					seen[clean] = true
				}
			}
			uctx.SkillRoots = ordered
		}
	}
	if e.config.FingerprintBaseline != nil {
		uctx.FingerprintBaseline = e.config.FingerprintBaseline()
	}
	if e.config.BindCheckpoint != nil {
		e.config.BindCheckpoint(ctx, uctx)
	}
	uctx.RecordFileChange = func(changeCtx context.Context, change tool.FileChange) {
		if e.config.RecordFileChange != nil {
			e.config.RecordFileChange(changeCtx, uctx, change)
		}
	}
	uctx.OnTodosUpdated = func(todoCtx context.Context, todos []tool.TodoItem) {
		if e.config.OnTodosUpdated != nil {
			e.config.OnTodosUpdated(todoCtx, string(cfg.ID), cfg.WorkDir, todos)
		}
	}
	uctx.BatchLookup = e.config.Tools.Find
	uctx.BatchTools = e.config.Tools.All
	executor := NewToolExecutorWithPermissions(e.config.Tools, e.config.Hooks, e.config.Permissions).WithGuardrail(e.config.Guardrail).WithAllowedTools(allowed)
	executor.readOnly = cfg.AgentType == "explorer" || cfg.AgentType == "reviewer"
	uctx.BatchDispatch = func(batchCtx context.Context, name string, input json.RawMessage) (*tool.ContentBlock, error) {
		if name == tool.BatchToolName {
			return nil, fmt.Errorf("nested batches are not supported")
		}
		if name == tool.ModeSwitchToolName || localWorkerContextTool(name) {
			return tool.ErrorResult("tool is not available in a child batch"), nil
		}
		result := executor.Execute(batchCtx, ToolCall{Name: name, Input: input}, ToolEnv{UseContext: uctx, OutputManaged: true})
		return result.Content, nil
	}
	return executor.Execute(ctx, call, ToolEnv{UseContext: uctx})
}
