package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/httpproxy"
	"github.com/solosw/solcode/internal/scion"
	"github.com/solosw/solcode/internal/tool"
)

type workerSettings struct {
	configJSON   []byte
	override     string
	appendPrompt string
	registry     *tool.Registry
}

type nativeSubagentRunner struct {
	runtime         *scion.NativeRuntime
	snapshot        func() (scion.WorkerInit, error)
	execute         func(context.Context, agent.AgentConfig, engine.ToolCall, *tool.UseContext) engine.ToolResult
	onProgress      func(tool.AgentProgressEvent)
	onUsage         func(engine.Usage)
	mode            func() string
	pendingMessages func(context.Context, agent.AgentConfig) ([]agent.Message, error)
	ackMessages     func(context.Context, agent.AgentConfig, []string) error
	eventSource     func() tool.AgentEventSource
	readMemory      func(context.Context, agent.AgentConfig, tool.MemoryReadRequest) (tool.MemoryReadResult, error)
}

var _ agent.Runner = (*nativeSubagentRunner)(nil)
var _ agent.PersistentRunner = (*nativeSubagentRunner)(nil)

func (a *App) refreshSubagentWorkerSettings() error {
	data, err := json.Marshal(a.Config)
	if err != nil {
		return fmt.Errorf("snapshot subagent configuration: %w", err)
	}
	a.subagentSettings.Store(&workerSettings{configJSON: data, override: a.Config.SystemPromptOverride, appendPrompt: a.Config.SystemPromptAppend, registry: a.Tools})
	return nil
}
func (a *App) subagentWorkerSnapshot() (scion.WorkerInit, error) {
	settings := a.subagentSettings.Load()
	if settings == nil {
		return scion.WorkerInit{}, fmt.Errorf("subagent configuration is unavailable")
	}
	var cfg config.Config
	if err := json.Unmarshal(settings.configJSON, &cfg); err != nil {
		return scion.WorkerInit{}, err
	}
	cfg.Proxy = httpproxy.Get()
	cfg.PermissionMode = a.Permissions.Mode()
	cfg.Permissions.Mode = cfg.PermissionMode
	init := scion.WorkerInit{Version: scion.WorkerProtocolVersion, Config: cfg, SystemPromptOverride: settings.override, SystemPromptAppend: settings.appendPrompt}
	for _, t := range settings.registry.All() {
		init.Tools = append(init.Tools, tool.ToolInfo{Name: t.Name(), Description: t.Description(), Parameters: t.InputSchema()})
	}
	return init, nil
}
func newNativeSubagentRunner(executable string, args []string, snapshot func() (scion.WorkerInit, error), execute func(context.Context, agent.AgentConfig, engine.ToolCall, *tool.UseContext) engine.ToolResult, onProgress func(tool.AgentProgressEvent), onUsage func(engine.Usage), mode func() string) (*nativeSubagentRunner, error) {
	rt, err := scion.NewNativeRuntime(executable, args)
	if err != nil {
		return nil, err
	}
	return &nativeSubagentRunner{runtime: rt, snapshot: snapshot, execute: execute, onProgress: onProgress, onUsage: onUsage, mode: mode}, nil
}
func (a *App) newSubagentRunner() (*nativeSubagentRunner, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if err := a.refreshSubagentWorkerSettings(); err != nil {
		return nil, err
	}
	runner, err := newNativeSubagentRunner(executable, []string{"--subagent-worker"}, a.subagentWorkerSnapshot, func(ctx context.Context, cfg agent.AgentConfig, call engine.ToolCall, uctx *tool.UseContext) engine.ToolResult {
		return a.Engine.ExecuteChildTool(ctx, cfg, call, uctx)
	}, a.onAgentProgress, a.emitUsage, func() string { return string(a.Permissions.Mode()) })
	if err != nil {
		return nil, err
	}
	runner.readMemory = a.readWorkerMemory
	runner.pendingMessages = func(ctx context.Context, cfg agent.AgentConfig) ([]agent.Message, error) {
		return a.Coordinator.PendingMessages(ctx, cfg.ID, cfg.RunID)
	}
	runner.ackMessages = func(ctx context.Context, cfg agent.AgentConfig, ids []string) error {
		return a.Coordinator.AckMessages(ctx, cfg.ID, cfg.RunID, ids)
	}
	runner.eventSource = func() tool.AgentEventSource {
		source, _ := a.Tools.Find(tool.TaskToolName).(tool.AgentEventSource)
		return source
	}
	return runner, nil
}
func (r *nativeSubagentRunner) Run(ctx context.Context, cfg agent.AgentConfig) agent.AgentResult {
	return r.RunSession(ctx, agent.SessionRequest{Config: cfg})
}
func (r *nativeSubagentRunner) RunSession(ctx context.Context, req agent.SessionRequest) (result agent.AgentResult) {
	cfg := req.Config
	cfg.AllowedTools = slices.Clone(cfg.AllowedTools)
	result = agent.AgentResult{AgentID: cfg.ID, RunID: cfg.RunID}
	fail := func(err error) agent.AgentResult { result.Error = err.Error(); result.NoRetry = true; return result }
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	init, err := r.snapshot()
	if err != nil {
		return fail(err)
	}
	archiveDir, err := os.MkdirTemp("", "solcode-worker-ipc-*")
	if err != nil {
		return fail(err)
	}
	defer func() {
		if err := os.RemoveAll(archiveDir); err != nil {
			cleanupError := "clean worker archives: " + err.Error()
			if result.Error == "" {
				result.Error = cleanupError
			} else {
				result.Error += "; " + cleanupError
			}
			result.NoRetry = true
		}
	}()
	init.ArchiveDir = archiveDir
	init.Agent, init.Snapshot, init.ParentContext, init.RecoveryNote = cfg, req.Snapshot, cfg.ParentContext, cfg.RecoveryNote
	// The worker may persist its final checkpoint after model cancellation.
	// Its process lifetime is bounded independently by the parent's cleanup path.
	processCtx, cancelProcess := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelProcess()
	id, err := r.runtime.Run(processCtx, scionruntime.RunConfig{Name: string(cfg.ID), Workspace: cfg.WorkDir, Image: r.runtime.Executable(), Labels: map[string]string{api.LabelAgentID: string(cfg.ID), api.LabelRunID: cfg.RunID, "scion.project_path": cfg.ProjectDir, "scion.project_id": cfg.ProjectDir}})
	if err != nil {
		return fail(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := r.runtime.Delete(cleanup, scionruntime.RunRef{ID: id, RunID: cfg.RunID}); err != nil {
			cleanupError := "reap subagent worker: " + err.Error()
			if result.Error == "" {
				result.Error = cleanupError
			} else {
				result.Error += "; " + cleanupError
			}
			result.NoRetry = true
		}
	}()
	conn, err := r.runtime.Connection(id)
	if err != nil {
		return fail(err)
	}
	// A final protocol frame precedes the worker's natural exit. Let it exit
	// before Delete applies the stop policy used for failed or canceled runs.
	defer func() {
		if result.Error == "" {
			timer := time.NewTimer(2 * time.Second)
			defer timer.Stop()
			select {
			case <-conn.Done:
			case <-timer.C:
			}
		}
	}()
	final := make(chan agent.AgentResult, 1)
	control := newWorkerHostControl(r, cfg)
	var active atomic.Bool
	active.Store(true)
	defer active.Store(false)
	peer := scion.NewWorkerPeer(processCtx, conn.Stdout, func(ctx context.Context, frame scion.WorkerFrame) error { return conn.WriteJSONContext(ctx, frame) }, func(rpcCtx context.Context, frame scion.WorkerFrame) (scion.WorkerFrame, error) {
		if !active.Load() || frame.AgentID != string(cfg.ID) || frame.RunID != cfg.RunID {
			return scion.WorkerFrame{}, fmt.Errorf("worker invocation identity mismatch")
		}
		if response, handled, err := control.handle(rpcCtx, frame); handled {
			return response, err
		}
		switch frame.Kind {
		case "read_memory":
			if frame.MemoryRead == nil {
				return scion.WorkerFrame{}, fmt.Errorf("missing worker memory request")
			}
			if r.readMemory == nil {
				return scion.WorkerFrame{}, fmt.Errorf("memory is not enabled for this session")
			}
			request, err := workerMemoryRequest(cfg, *frame.MemoryRead)
			if err != nil {
				return scion.WorkerFrame{}, err
			}
			memoryCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(rpcCtx, cancel)
			defer stop()
			response, err := r.readMemory(memoryCtx, cfg, request)
			return scion.WorkerFrame{MemoryResult: &response}, err
		case "checkpoint":
			if frame.Checkpoint == nil {
				return scion.WorkerFrame{}, fmt.Errorf("missing worker checkpoint")
			}
			if req.Save != nil {
				if err := req.Save(*frame.Checkpoint); err != nil {
					return scion.WorkerFrame{}, err
				}
				control.saved(*frame.Checkpoint)
			}
			return scion.WorkerFrame{}, nil
		case "tool":
			if frame.Tool == nil {
				return scion.WorkerFrame{}, fmt.Errorf("missing worker tool call")
			}
			wire := frame.Tool.Context
			if wire.AgentID != string(cfg.ID) || wire.RunID != cfg.RunID || wire.SessionID != string(cfg.ID) || wire.WorkDir != cfg.WorkDir || wire.AgentRole != string(cfg.Role) || wire.ProjectDir != cfg.ProjectDir || wire.SwarmID != cfg.SwarmID || wire.WorkspaceMode != cfg.WorkspaceMode {
				return scion.WorkerFrame{}, fmt.Errorf("worker tool caller identity mismatch")
			}
			if r.execute == nil {
				return scion.WorkerFrame{}, fmt.Errorf("host tool executor unavailable")
			}
			toolCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(rpcCtx, cancel)
			defer stop()
			response := r.execute(toolCtx, cfg, frame.Tool.Call, wire.UseContext())
			mode := ""
			if r.mode != nil {
				mode = r.mode()
			}
			return scion.WorkerFrame{ToolResult: &response, PermissionMode: mode}, nil
		case "progress":
			if frame.Progress == nil || frame.Progress.AgentID != string(cfg.ID) || frame.Progress.RunID != cfg.RunID {
				return scion.WorkerFrame{}, fmt.Errorf("worker progress identity mismatch")
			}
			if r.onProgress != nil {
				r.onProgress(*frame.Progress)
			}
		case "usage":
			if frame.Usage == nil {
				return scion.WorkerFrame{}, fmt.Errorf("missing worker usage")
			}
			if r.onUsage != nil {
				r.onUsage(*frame.Usage)
			}
		case "result":
			if frame.Result == nil || frame.Result.AgentID != cfg.ID {
				return scion.WorkerFrame{}, fmt.Errorf("invalid worker result")
			}
			done := *frame.Result
			done.RunID = cfg.RunID
			select {
			case final <- done:
			default:
				return scion.WorkerFrame{}, fmt.Errorf("duplicate worker result")
			}
		default:
			return scion.WorkerFrame{}, fmt.Errorf("unknown worker frame %q", frame.Kind)
		}
		return scion.WorkerFrame{}, nil
	})
	defer peer.Close()
	if _, err := peer.Request(ctx, scion.WorkerFrame{Kind: "init", AgentID: string(cfg.ID), RunID: cfg.RunID, Init: &init}); err != nil {
		return fail(err)
	}
	select {
	case result = <-final:
		return result
	case <-peer.Context().Done():
		// A final frame can be followed immediately by EOF.
		select {
		case result = <-final:
			return result
		default:
			return fail(context.Cause(peer.Context()))
		}
	case <-ctx.Done():
		cleanup, cancel := context.WithTimeout(processCtx, 2*time.Second)
		defer cancel()
		_ = peer.Notify(cleanup, scion.WorkerFrame{Kind: "cancel", AgentID: string(cfg.ID), RunID: cfg.RunID})
		select {
		case result = <-final:
		case <-peer.Context().Done():
		case <-cleanup.Done():
		}
		return fail(ctx.Err())
	}
}
func (r *nativeSubagentRunner) Close(ctx context.Context) error { return r.runtime.Close(ctx) }
