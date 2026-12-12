package app

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/contextcompression"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/tool"
)

// ExternalToolSession owns the application and transcript of one external client.
// Calls are serialized because checkpoint and transcript state belong to App.
type ExternalToolSession struct {
	app      *App
	current  *session.Session
	todoPath string
	ctx      context.Context
	cancel   context.CancelFunc
	gate     chan struct{}
	stateMu  sync.Mutex // BatchTool may run context operations concurrently.
	close    sync.Once
	closeErr error
}

func NewExternalToolSession(cfg config.Config) (*ExternalToolSession, error) {
	workDir, err := filepath.Abs(cfg.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("external tool working directory: %w", err)
	}
	cfg.WorkDir = workDir
	cfg.PermissionMode, cfg.Permissions.Mode = permission.ModeBypass, permission.ModeBypass
	// MCP clients own model inference; external tool execution never initializes
	// the agent's decision, memory embedding, organizer or image model runtimes.
	cfg.Jev.Enabled = false
	cfg.Memory.Enabled = false
	cfg.Memory.Embedding.Enabled = false
	cfg.Memory.Organizer.Enabled = false
	imageEnabled := false
	cfg.Image.Enabled = &imageEnabled
	id := "mcp-" + rand.Text()
	cfg.Session.DefaultSession = id
	application, err := New(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	current := session.NewSession(session.SessionID(id), workDir, cfg.Model)
	current.Compression = contextcompression.New()
	s := &ExternalToolSession{
		app: application, current: current,
		todoPath: filepath.Join(config.ProjectStateDir(workDir), "mcp", id, "todos.json"),
		ctx:      ctx, cancel: cancel, gate: make(chan struct{}, 1),
	}
	filterExternalTools(application.Tools)
	return s, nil
}

// filterExternalTools restricts the execution registry itself, so discovery,
// aliases and BatchTool all see the same external tool boundary.
func filterExternalTools(registry *tool.Registry) {
	var exposed []tool.Tool
	for _, selected := range registry.All() {
		switch selected.Name() {
		case tool.EventToolName, "Task", "Subagent", "AskParent", "ReplyChild", "AskUser", "ModeSwitch",
			"ImageGenerate", "ImageEdit", "ReadObservation":
			continue
		}
		exposed = append(exposed, selected)
	}
	registry.ReplaceAll(exposed)
}

func (s *ExternalToolSession) acquire(ctx context.Context) (context.Context, func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	cleanup := func() { stop(); cancel() }
	select {
	case s.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-s.gate
			cleanup()
			return nil, nil, err
		}
		if err := s.ctx.Err(); err != nil {
			<-s.gate
			cleanup()
			return nil, nil, err
		}
		return ctx, func() { <-s.gate; cleanup() }, nil
	case <-ctx.Done():
		cleanup()
		return nil, nil, ctx.Err()
	}
}

// Tools includes external-safe builtins, wrapped primitives and configured MCP tools.
func (s *ExternalToolSession) Tools(ctx context.Context) ([]tool.Tool, error) {
	ctx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.app.EnsureMCPTools(ctx); err != nil {
		return nil, err
	}
	filterExternalTools(s.app.Tools)
	return s.app.Tools.All(), nil
}

func (s *ExternalToolSession) Call(ctx context.Context, name string, input json.RawMessage) (*tool.ContentBlock, error) {
	ctx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	if !json.Valid(input) {
		return nil, fmt.Errorf("invalid tool arguments")
	}
	a := s.app
	if err := a.EnsureMCPTools(ctx); err != nil {
		return nil, err
	}
	filterExternalTools(a.Tools)
	if a.Tools.Find(name) == nil {
		return tool.ErrorResult(fmt.Sprintf("tool %q is not available over MCP", name)), nil
	}
	if a.Config.Checkpoint.Enabled {
		var end func()
		ctx, end, err = a.beginCheckpointRun(ctx, string(s.current.Metadata.ID), a.Config.WorkDir, name)
		if err != nil {
			return nil, err
		}
		defer end()
	}
	id := "call-" + rand.Text()
	s.stateMu.Lock()
	s.current.Append(sdk.NewAssistantMessage(sdk.NewToolUseBlock(id, input, name)))
	err = s.current.Compression.Sync(s.current.Messages)
	snapshot := agent.Snapshot{Messages: s.current.CopyMessages(), Compression: s.current.Compression.Clone()}
	if err == nil {
		err = s.save(ctx)
	}
	s.stateMu.Unlock()
	if err != nil {
		return nil, err
	}
	uctx := &tool.UseContext{
		SessionID: string(s.current.Metadata.ID), AgentID: string(s.current.Metadata.ID), AgentRole: string(agent.AgentRoleMain),
		RunID: "run-" + rand.Text(), MessageID: id, WorkDir: a.Config.WorkDir,
		PermissionMode: string(a.Permissions.Mode()), ParentContext: snapshot,
		SkillRoots: skillRoots(a.SkillRegistry), TodoPath: s.todoPath,
		Status: a.onStatus, OnAgentProgress: a.onAgentProgress,
		BatchTools: a.Tools.All, BatchLookup: a.Tools.Find, ContextControl: s.contextControl,
	}
	if record := newFileChangeRecorder(a.ChangeGraph); record != nil {
		uctx.RecordFileChange = func(ctx context.Context, change tool.FileChange) { record(ctx, uctx, change) }
	}
	if a.Config.Checkpoint.Enabled {
		a.bindRunCheckpoint(ctx, uctx)
	}
	executor := engine.NewToolExecutorWithPermissions(a.Tools, a.Hooks, a.Permissions)
	uctx.BatchDispatch = func(ctx context.Context, name string, input json.RawMessage) (*tool.ContentBlock, error) {
		selected := a.Tools.Find(name)
		if selected != nil && selected.Name() == tool.BatchToolName {
			return nil, fmt.Errorf("nested batches are not supported")
		}
		child := *uctx
		child.PermissionMode = string(a.Permissions.Mode())
		return executor.Execute(ctx, engine.ToolCall{Name: name, Input: input}, engine.ToolEnv{UseContext: &child, OutputManaged: true}).Content, nil
	}
	result := executor.Execute(ctx, engine.ToolCall{Name: name, Input: input}, engine.ToolEnv{UseContext: uctx})
	s.stateMu.Lock()
	apiResult := cpanthropic.ToolResult{ToolUseID: id, Text: result.Content.Text, IsError: result.IsError}
	if result.Content.Type == "image" {
		apiResult.ImageMimeType, apiResult.ImageData = result.Content.MimeType, result.Content.Data
	}
	for _, image := range result.Content.Images {
		if image.Type == "image" && image.Data != "" {
			apiResult.ImageBlocks = append(apiResult.ImageBlocks, sdk.ToolResultBlockParamContentUnion{OfImage: &sdk.ImageBlockParam{Source: sdk.ImageBlockParamSourceUnion{OfBase64: &sdk.Base64ImageSourceParam{MediaType: sdk.Base64ImageSourceMediaType(image.MimeType), Data: image.Data}}}})
		}
	}
	s.current.Append(sdk.NewUserMessage(cpanthropic.ToolResultBlock(apiResult)))
	err = s.current.Compression.Sync(s.current.Messages)
	if err == nil {
		err = s.save(context.WithoutCancel(ctx))
	}
	s.stateMu.Unlock()
	return result.Content, err
}

func (s *ExternalToolSession) save(ctx context.Context) error {
	if s.app.Sessions == nil {
		return nil
	}
	return s.app.Sessions.Save(ctx, s.current)
}

func (s *ExternalToolSession) contextControl(ctx context.Context, name string, request contextcompression.Request) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	next := s.current.Compression.Clone()
	var data any
	var err error
	changed := false
	budget := int(s.app.Config.MaxContextTokens)
	switch name {
	case tool.ACPStatusToolName:
		switch request.View {
		case "overview", "ranges":
			data = next.Overview(budget, request.Limit)
		case "", "messages":
			data = next.StatusPage(budget, request.Offset, request.Limit)
		default:
			return nil, fmt.Errorf("unknown status view %q", request.View)
		}
	case tool.SearchContextToolName:
		data, err = next.Search(request.Query, request.Offset, request.Limit)
	case tool.DecompressToolName:
		if request.Restore {
			err = next.Restore(request.BlockID, request.Deep, budget*3/4)
			changed = err == nil
			data = map[string]any{"restored": changed, "block_id": request.BlockID}
		} else {
			data, err = next.Read(request.BlockID, request.Deep, request.Offset, request.Limit)
		}
	case tool.CompressToolName:
		var ref string
		ref, err = next.Compress(request)
		changed = err == nil
		data = map[string]any{"block_id": ref, "revision": next.Revision}
	default:
		return nil, fmt.Errorf("unknown context operation %q", name)
	}
	if err != nil {
		return nil, err
	}
	if changed {
		view, err := next.Messages()
		if err != nil {
			return nil, err
		}
		s.current.ReplaceMessages(view)
	}
	s.current.Compression = next
	return data, nil
}

func (s *ExternalToolSession) Close() error {
	s.close.Do(func() {
		s.cancel()
		s.gate <- struct{}{}
		defer func() { <-s.gate }()
		s.closeErr = s.app.Close()
	})
	return s.closeErr
}
