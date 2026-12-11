package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sync/atomic"

	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/hook"
	"github.com/solosw/solcode/internal/httpproxy"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/scion"
	"github.com/solosw/solcode/internal/tool"
)

type workerEngineFactory func(scion.WorkerInit, *scion.WorkerPeer, context.CancelFunc) *engine.Engine

// RunSubagentWorker serves one model run over private stdio. It creates neither
// an App nor a Coordinator: all tools and nested agents belong to the host.
func RunSubagentWorker(ctx context.Context, input io.Reader, output io.Writer) error {
	return runSubagentWorker(ctx, input, output, newWorkerEngine)
}
func runSubagentWorker(ctx context.Context, input io.Reader, output io.Writer, factory workerEngineFactory) error {
	initRequests := make(chan scion.WorkerInit, 1)
	modelCtx, cancelModel := context.WithCancel(ctx)
	defer cancelModel()
	var identity atomic.Pointer[agent.AgentConfig]
	peer := scion.NewWorkerPeer(ctx, input, scion.JSONWorkerWriter(output), func(ctx context.Context, frame scion.WorkerFrame) (scion.WorkerFrame, error) {
		switch frame.Kind {
		case "init":
			if frame.Init == nil || frame.Init.Version != scion.WorkerProtocolVersion {
				return scion.WorkerFrame{}, fmt.Errorf("unsupported subagent worker protocol")
			}
			cfg := frame.Init.Agent
			if !agent.ValidID(string(cfg.ID)) || cfg.RunID == "" || !filepath.IsAbs(cfg.WorkDir) || cfg.Role == agent.AgentRoleMain || frame.AgentID != string(cfg.ID) || frame.RunID != cfg.RunID {
				return scion.WorkerFrame{}, fmt.Errorf("invalid subagent worker identity")
			}
			if !identity.CompareAndSwap(nil, &cfg) {
				return scion.WorkerFrame{}, fmt.Errorf("worker already initialized")
			}
			initRequests <- *frame.Init
		case "cancel":
			cfg := identity.Load()
			if cfg == nil || frame.AgentID != string(cfg.ID) || frame.RunID != cfg.RunID {
				return scion.WorkerFrame{}, fmt.Errorf("cancel identity mismatch")
			}
			cancelModel()
		default:
			return scion.WorkerFrame{}, fmt.Errorf("unexpected host frame %q", frame.Kind)
		}
		return scion.WorkerFrame{}, nil
	})
	defer peer.Close()
	stop := context.AfterFunc(peer.Context(), cancelModel)
	defer stop()
	var init scion.WorkerInit
	select {
	case init = <-initRequests:
	case <-peer.Context().Done():
		return context.Cause(peer.Context())
	}
	init.Agent.ParentContext, init.Agent.RecoveryNote = init.ParentContext, init.RecoveryNote
	eng := factory(init, peer, cancelModel)
	result := eng.RunSession(modelCtx, agent.SessionRequest{Config: init.Agent, Snapshot: init.Snapshot, Save: func(cp agent.Checkpoint) error {
		_, err := peer.Request(peer.Context(), scion.WorkerFrame{Kind: "checkpoint", AgentID: string(init.Agent.ID), RunID: init.Agent.RunID, Checkpoint: &cp})
		return err
	}})
	result.AgentID, result.RunID = init.Agent.ID, init.Agent.RunID
	return peer.Notify(peer.Context(), scion.WorkerFrame{Kind: "result", AgentID: string(init.Agent.ID), RunID: init.Agent.RunID, Result: &result})
}
func workerEngineConfig(init scion.WorkerInit, peer *scion.WorkerPeer, cancelModel context.CancelFunc) engine.Config {
	cfg := init.Config
	cfg.SystemPromptOverride, cfg.SystemPromptAppend = init.SystemPromptOverride, init.SystemPromptAppend
	httpproxy.Apply(cfg.Proxy)
	client := cpanthropic.NewClient(cpanthropic.Options{APIKey: cfg.APIKey, BaseURL: cfg.BaseURL, Format: cfg.APIFormat})
	registry := tool.NewRegistry()
	local := make(map[string]tool.Tool)
	var memory tool.MemoryReader
	if cfg.Memory.Enabled {
		memory = &workerMemoryReader{peer: peer, agent: init.Agent}
	}
	for _, t := range tool.ContextTools(memory) {
		local[t.Name()] = t
	}
	for _, info := range init.Tools {
		if t := local[info.Name]; t != nil {
			registry.Register(t)
		} else {
			registry.Register(&workerSchemaTool{info: info})
		}
	}
	permissions := permission.NewServiceWithConfig(cfg.Permissions)
	permissions.SetMode(cfg.PermissionMode)
	notify := func(frame scion.WorkerFrame) {
		frame.AgentID, frame.RunID = string(init.Agent.ID), init.Agent.RunID
		if err := peer.Notify(peer.Context(), frame); err != nil {
			cancelModel()
		}
	}
	onUsage := func(usage engine.Usage) { notify(scion.WorkerFrame{Kind: "usage", Usage: &usage}) }
	onProgress := func(progress tool.AgentProgressEvent) {
		notify(scion.WorkerFrame{Kind: "progress", Progress: &progress})
	}
	ec := engineConfig(cfg, client, hook.NewRuntime(cfg.Hooks), registry, permissions, nil, nil, nil, nil, onUsage, nil, onProgress, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	ec.TodoPath = config.DefaultTodoPath(init.Agent.WorkDir)
	// Observation archives belong to the host's durable checkpoints. Workers
	// retain their complete compression state through the Save RPC instead.
	ec.SubagentSessionDir = ""
	ec.CompactionTriggerPercent = cfg.Memory.CompactionTriggerPercent
	ec.PendingAgentMessages = func(ctx context.Context, _ agent.AgentConfig) ([]agent.Message, error) {
		response, err := peer.Request(ctx, scion.WorkerFrame{Kind: "pending_messages", AgentID: string(init.Agent.ID), RunID: init.Agent.RunID})
		return response.Messages, err
	}
	ec.AckAgentMessages = func(ctx context.Context, _ agent.AgentConfig, ids []string) error {
		_, err := peer.Request(ctx, scion.WorkerFrame{Kind: "ack_messages", AgentID: string(init.Agent.ID), RunID: init.Agent.RunID, MessageIDs: ids})
		return err
	}
	ec.AgentEventSource = &workerRemoteEvents{peer: peer, cfg: init.Agent, cancel: cancelModel}
	ec.ParentToolExecutor = func(ctx context.Context, call engine.ToolCall, uctx *tool.UseContext) engine.ToolResult {
		response, err := peer.Request(ctx, scion.WorkerFrame{Kind: "tool", AgentID: string(init.Agent.ID), RunID: init.Agent.RunID, Tool: &scion.WorkerToolCall{Call: call, Context: scion.InvocationFrom(uctx)}})
		if err != nil {
			return engine.ToolResult{Content: tool.ErrorResult(err.Error()), IsError: true}
		}
		if response.PermissionMode != "" {
			permissions.SetMode(permission.Mode(response.PermissionMode))
		}
		if response.ToolResult == nil {
			return engine.ToolResult{Content: tool.ErrorResult("missing host tool response"), IsError: true}
		}
		return *response.ToolResult
	}
	return ec
}
func newWorkerEngine(init scion.WorkerInit, peer *scion.WorkerPeer, cancel context.CancelFunc) *engine.Engine {
	return engine.NewEngine(workerEngineConfig(init, peer, cancel))
}

// These entries supply model schemas only. All invocation goes through the
// host executor; accidentally invoking a schema entry must fail closed.
type workerSchemaTool struct {
	tool.BaseTool
	info tool.ToolInfo
}

func (t *workerSchemaTool) Name() string                { return t.info.Name }
func (t *workerSchemaTool) Description() string         { return t.info.Description }
func (t *workerSchemaTool) InputSchema() map[string]any { return t.info.Parameters }
func (t *workerSchemaTool) Invoke(context.Context, *tool.UseContext, json.RawMessage) (*tool.ContentBlock, error) {
	return nil, fmt.Errorf("tool %s requires the host executor", t.info.Name)
}
