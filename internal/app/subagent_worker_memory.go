package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/scion"
	"github.com/solosw/solcode/internal/tool"
)

// Only the memory lookup crosses IPC; the worker retains its conversation and
// context-control callbacks. The host owns both the reader and access scope.
type workerMemoryReader struct {
	peer  *scion.WorkerPeer
	agent agent.AgentConfig
}

var _ tool.MemoryReader = (*workerMemoryReader)(nil)

func (r *workerMemoryReader) ReadMemory(ctx context.Context, req tool.MemoryReadRequest) (tool.MemoryReadResult, error) {
	response, err := r.peer.Request(ctx, scion.WorkerFrame{Kind: "read_memory", AgentID: string(r.agent.ID), RunID: r.agent.RunID, MemoryRead: &req})
	if err != nil {
		return tool.MemoryReadResult{}, err
	}
	if response.MemoryResult == nil {
		return tool.MemoryReadResult{}, fmt.Errorf("missing host memory response")
	}
	return *response.MemoryResult, nil
}

func workerMemoryRequest(cfg agent.AgentConfig, req tool.MemoryReadRequest) (tool.MemoryReadRequest, error) {
	if !agent.ValidID(string(cfg.ID)) || cfg.RunID == "" || (cfg.Role != agent.AgentRoleTask && cfg.Role != agent.AgentRoleSub) {
		return tool.MemoryReadRequest{}, fmt.Errorf("memory requires an authenticated child run")
	}
	if req.SessionID != string(cfg.ID) || req.WorkDir != cfg.WorkDir {
		return tool.MemoryReadRequest{}, fmt.Errorf("worker memory scope mismatch")
	}
	// An isolated worktree/empty workspace belongs to the original project. It
	// never grants access to its parent's or a sibling's session memory.
	req.WorkDir = cfg.ProjectWorkDir()
	return req, nil
}
func (a *App) readWorkerMemory(ctx context.Context, cfg agent.AgentConfig, req tool.MemoryReadRequest) (tool.MemoryReadResult, error) {
	if err := ctx.Err(); err != nil {
		return tool.MemoryReadResult{}, err
	}
	if req.SessionID != string(cfg.ID) || req.WorkDir != cfg.ProjectWorkDir() {
		return tool.MemoryReadResult{}, fmt.Errorf("worker memory scope mismatch")
	}
	allowed := cfg.AllowedTools
	if cfg.AgentType != "" {
		role, err := agent.LoadRole(cfg.AgentType, cfg.ProjectWorkDir())
		if err != nil {
			return tool.MemoryReadResult{}, fmt.Errorf("resolve child memory role: %w", err)
		}
		allowed = agent.IntersectTools(allowed, role.AllowedTools)
	}
	if len(allowed) > 0 && !slices.Contains(allowed, tool.SearchContextToolName) {
		return tool.MemoryReadResult{}, fmt.Errorf("search_context is not in this agent's allowed_tools")
	}
	if a == nil || a.Tools == nil {
		return tool.MemoryReadResult{}, fmt.Errorf("host memory tool is unavailable")
	}
	selected := a.Tools.Find(tool.SearchContextToolName)
	if selected == nil {
		return tool.MemoryReadResult{}, fmt.Errorf("host memory tool is unavailable")
	}
	input, err := json.Marshal(map[string]any{"source": "memory", "id": req.ID, "query": req.Query, "kind": req.Kind, "scope": req.Scope, "limit": req.Limit})
	if err != nil {
		return tool.MemoryReadResult{}, err
	}
	if a.Permissions != nil {
		decision := a.Permissions.CheckForAgent(selected, input, true)
		if !decision.Allowed {
			return tool.MemoryReadResult{}, fmt.Errorf("%s", decision.Reason)
		}
	}
	return a.ReadMemory(ctx, req)
}
