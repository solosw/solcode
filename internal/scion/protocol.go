package scion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/tool"
)

const WorkerProtocolVersion = 2

type WorkerInit struct {
	ArchiveDir           string `json:"archive_dir,omitempty"`
	Version              int
	Config               config.Config
	Agent                agent.AgentConfig
	Snapshot             agent.Snapshot
	ParentContext        agent.Snapshot
	RecoveryNote         string
	Tools                []tool.ToolInfo
	SystemPromptOverride string
	SystemPromptAppend   string
}

// InvocationContext contains conversation data and provenance only. The host
// rebuilds live permissions and all capability callbacks before executing a tool.
type InvocationContext struct {
	SessionID      string
	RunID          string
	MessageID      string
	WorkDir        string
	ProjectDir     string
	SwarmID        string
	WorkspaceMode  agent.WorkspaceMode
	AgentID        string
	AgentRole      string
	SkillRoots     []string
	AllowedTools   []string
	PermissionMode string
	ParentContext  agent.Snapshot
}

func InvocationFrom(uctx *tool.UseContext) InvocationContext {
	if uctx == nil {
		return InvocationContext{}
	}
	return InvocationContext{SessionID: uctx.SessionID, RunID: uctx.RunID, MessageID: uctx.MessageID, WorkDir: uctx.WorkDir, ProjectDir: uctx.ProjectDir, SwarmID: uctx.SwarmID, WorkspaceMode: uctx.WorkspaceMode, AgentID: uctx.AgentID, AgentRole: uctx.AgentRole, SkillRoots: uctx.SkillRoots, AllowedTools: uctx.AllowedTools, PermissionMode: uctx.PermissionMode, ParentContext: uctx.ParentContext}
}
func (c InvocationContext) UseContext() *tool.UseContext {
	return &tool.UseContext{SessionID: c.SessionID, RunID: c.RunID, MessageID: c.MessageID, WorkDir: c.WorkDir, ProjectDir: c.ProjectDir, SwarmID: c.SwarmID, WorkspaceMode: c.WorkspaceMode, AgentID: c.AgentID, AgentRole: c.AgentRole, SkillRoots: c.SkillRoots, AllowedTools: c.AllowedTools, PermissionMode: c.PermissionMode, ParentContext: c.ParentContext}
}

type WorkerToolCall struct {
	Call    engine.ToolCall
	Context InvocationContext
}

type WorkerEvents struct {
	Revision  uint64 `json:"revision"`
	Live      bool   `json:"live"`
	Questions bool   `json:"questions"`
}

type WorkerFrame struct {
	Archives       map[string]string `json:"archives,omitempty"`
	Kind           string
	MemoryRead     *tool.MemoryReadRequest  `json:"memory_read,omitempty"`
	MemoryResult   *tool.MemoryReadResult   `json:"memory_result,omitempty"`
	Messages       []agent.Message          `json:"messages,omitempty"`
	MessageIDs     []string                 `json:"message_ids,omitempty"`
	Events         *WorkerEvents            `json:"events,omitempty"`
	Notifications  []string                 `json:"notifications,omitempty"`
	ID             uint64                   `json:"id,omitempty"`
	AgentID        string                   `json:"agent_id,omitempty"`
	RunID          string                   `json:"run_id,omitempty"`
	Init           *WorkerInit              `json:"init,omitempty"`
	Checkpoint     *agent.Checkpoint        `json:"checkpoint,omitempty"`
	Tool           *WorkerToolCall          `json:"tool,omitempty"`
	ToolResult     *engine.ToolResult       `json:"tool_result,omitempty"`
	Result         *agent.AgentResult       `json:"result,omitempty"`
	Progress       *tool.AgentProgressEvent `json:"progress,omitempty"`
	Usage          *engine.Usage            `json:"usage,omitempty"`
	PermissionMode string                   `json:"permission_mode,omitempty"`
	Error          string                   `json:"error,omitempty"`
}

// WorkerPeer multiplexes requests while a tool waits for a parent answer. EOF
// cancels its context, including model calls and host tools still in flight.
type WorkerPeer struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	write    func(context.Context, WorkerFrame) error
	handle   func(context.Context, WorkerFrame) (WorkerFrame, error)
	seq      atomic.Uint64
	mu       sync.Mutex
	pending  map[uint64]chan WorkerFrame
	archives *workerArchives
}

func NewWorkerPeer(ctx context.Context, input io.Reader, write func(context.Context, WorkerFrame) error, handle func(context.Context, WorkerFrame) (WorkerFrame, error)) *WorkerPeer {
	ctx, cancel := context.WithCancelCause(ctx)
	p := &WorkerPeer{ctx: ctx, cancel: cancel, write: write, handle: handle, pending: make(map[uint64]chan WorkerFrame)}
	go p.read(input)
	return p
}
func (p *WorkerPeer) Context() context.Context { return p.ctx }
func (p *WorkerPeer) Close()                   { p.cancel(io.EOF) }
func (p *WorkerPeer) Notify(ctx context.Context, frame WorkerFrame) error {
	if err := context.Cause(p.ctx); err != nil {
		return err
	}
	if err := p.configureArchives(frame, true); err != nil {
		return err
	}
	if archives := p.archiveTransport(); archives != nil {
		var err error
		frame, err = archives.externalize(ctx, frame)
		if err != nil {
			return err
		}
	}
	return p.write(ctx, frame)
}
func (p *WorkerPeer) Request(ctx context.Context, frame WorkerFrame) (WorkerFrame, error) {
	frame.ID = p.seq.Add(1)
	reply := make(chan WorkerFrame, 1)
	p.mu.Lock()
	p.pending[frame.ID] = reply
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.pending, frame.ID); p.mu.Unlock() }()
	if err := p.Notify(ctx, frame); err != nil {
		return WorkerFrame{}, err
	}
	select {
	case response := <-reply:
		if response.Error != "" {
			return response, errors.New(response.Error)
		}
		return response, nil
	case <-ctx.Done():
		return WorkerFrame{}, ctx.Err()
	case <-p.ctx.Done():
		select {
		case response := <-reply:
			if response.Error != "" {
				return response, errors.New(response.Error)
			}
			return response, nil
		default:
			return WorkerFrame{}, context.Cause(p.ctx)
		}
	}
}
func (p *WorkerPeer) read(input io.Reader) {
	decoder := json.NewDecoder(input)
	for {
		var frame WorkerFrame
		if err := decoder.Decode(&frame); err != nil {
			p.cancel(fmt.Errorf("worker protocol closed: %w", err))
			return
		}
		if err := p.configureArchives(frame, false); err != nil {
			p.cancel(err)
			return
		}
		if len(frame.Archives) > 0 {
			archives := p.archiveTransport()
			if archives == nil {
				p.cancel(fmt.Errorf("worker archives are not configured"))
				return
			}
			if err := archives.hydrate(p.ctx, &frame); err != nil {
				p.cancel(err)
				return
			}
		}
		if frame.Kind == "reply" {
			p.mu.Lock()
			waiter := p.pending[frame.ID]
			p.mu.Unlock()
			if waiter != nil {
				select {
				case waiter <- frame:
				default:
				}
			}
			continue
		}
		if frame.ID == 0 {
			if _, err := p.handle(p.ctx, frame); err != nil {
				p.cancel(err)
				return
			}
			continue
		}
		go func() {
			response, err := p.handle(p.ctx, frame)
			response.Kind, response.ID = "reply", frame.ID
			response.AgentID, response.RunID = frame.AgentID, frame.RunID
			if err != nil {
				response.Error = err.Error()
			}
			if err := p.Notify(p.ctx, response); err != nil {
				p.cancel(err)
			}
		}()
	}
}

// JSONWorkerWriter serializes all stdout writes into complete JSON frames.
func JSONWorkerWriter(output io.Writer) func(context.Context, WorkerFrame) error {
	var mu sync.Mutex
	encoder := json.NewEncoder(output)
	return func(ctx context.Context, frame WorkerFrame) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		return encoder.Encode(frame)
	}
}
