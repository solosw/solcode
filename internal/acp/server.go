package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/app"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/skill"
	"github.com/solosw/solcode/internal/tool"
	"github.com/solosw/solcode/internal/trigger"
)

type AppFactory func(cfg config.Config, opts ...app.Option) (*app.App, config.Config, error)

type PromptFunc func(ctx context.Context, application *app.App, sessionID, prompt, workDir string, maxTurns int, emit StreamEmitter) (agent.AgentResult, error)

type StreamEmitter struct {
	Text          func(string)
	Thinking      func(string)
	ToolStart     func(name string, input json.RawMessage, toolUseID string)
	ToolDone      func(name string, output string, isError bool, toolUseID string)
	Usage         func(engine.Usage)
	Status        func(string)
	AgentProgress func(tool.AgentProgressEvent)
}

type Server struct {
	events             *EventBackend
	cfg                config.Config
	timeout            time.Duration
	maxTurns           int
	version            string
	newApp             AppFactory
	runPrompt          PromptFunc
	conn               *Conn
	mu                 sync.Mutex
	initialized        bool
	protocol           atomic.Int32
	v2SkillCommands    bool
	v2UpdatesMu        sync.Mutex
	v2Streams          map[string]v2Stream
	v2StreamEpoch      int64
	v2MessageSeq       atomic.Uint64
	clientCapabilities ClientCapabilities
	sessions           map[string]*acpSession
	sessionSeq         atomic.Uint64
	toolCallSeq        atomic.Uint64
}

type acpSession struct {
	id                   string
	diskID               string // persisted session id used by App.RunPromptWithSession
	workDir              string
	cfg                  config.Config
	application          *app.App
	mu                   sync.Mutex
	cancel               context.CancelFunc
	promptCtx            context.Context
	prompting            bool
	promptDone           chan struct{}
	closing              bool
	triggerID            string
	backendScheduler     *trigger.Scheduler
	triggerWake          chan struct{}
	triggerStop          chan struct{}
	triggerDetach        func()
	closeOnce            sync.Once
	v2Prompts            []v2PromptRecord
	promptCacheTimer     *time.Timer
	promptBodiesReleased bool
	v2Skills             map[string]skill.Definition
	pendingConfig        bool
	configNotices        []string
	toolCalls            map[string]string
	// toolCallsByID maps model tool_use ids (and generated ACP ids) to ACP toolCallIds.
	toolCallsByID map[string]string
	toolTitles    map[string]string
	// Retain terminal references when a later tool result replaces card content.
	toolTerminals map[string][]ToolCallContent
	// lastToolInput caches the most recent input per tool name for permission diffs.
	lastToolInput  map[string]json.RawMessage
	fsCapabilities FSClientCapabilities
	// Client-supplied MCP configuration is scoped to this session and never persisted.
	clientMCPNames map[string]bool
	baseMCPServers []config.MCPServerConfig
	// agentToolCalls maps nested subagent activity to ACP toolCallIds.
	agentToolCalls map[string]string
	// agentProgressLines accumulates process lines keyed by subagent toolCallId.
	agentProgressLines map[string][]string
	// Serialize child announcements and updates so no content precedes discovery.
	subagentMu       sync.Mutex
	subagentsEnabled bool
	subagents        map[string]*acpSubagent
}

func NewServer(cfg config.Config, timeout time.Duration, maxTurns int, version string, newApp AppFactory) *Server {
	if newApp == nil {
		newApp = defaultAppFactory
	}
	if version == "" {
		version = "dev"
	}
	return &Server{
		cfg:           cfg,
		timeout:       timeout,
		maxTurns:      maxTurns,
		version:       version,
		newApp:        newApp,
		sessions:      make(map[string]*acpSession),
		v2StreamEpoch: time.Now().UnixNano(),
	}
}

func defaultAppFactory(cfg config.Config, opts ...app.Option) (*app.App, config.Config, error) {
	application, err := app.New(cfg, opts...)
	return application, cfg, err
}

type readWriteCloser struct {
	io.Reader
	io.Writer
}

func (readWriteCloser) Close() error { return nil }

func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	return s.ServeConn(ctx, readWriteCloser{Reader: r, Writer: w})
}

// ServeConn serves one ACP connection and closes the server's session state when
// the connection ends. A Server is intended to serve one connection only.
func (s *Server) ServeConn(ctx context.Context, rw io.ReadWriteCloser) error {
	if rw == nil {
		return fmt.Errorf("ACP connection is nil")
	}
	s.conn = NewConn(rw, rw)
	defer s.Close()
	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		msg, err := s.conn.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if isResponse(msg) {
			continue
		}
		if len(msg.ID) == 0 {
			if msg.Method == MethodSessionCancel {
				_ = s.handleSessionCancel(msg)
			}
			continue
		}
		if msg.Method == MethodSessionPrompt {
			// Register cancellation before reading another message: a cancel
			// notification may already be queued immediately after this prompt.
			run, err := s.prepareSessionPrompt(ctx, msg)
			if err != nil {
				_ = s.conn.ReplyError(msg.ID, JSONRPCInternalError, err.Error())
			} else if run != nil {
				id := msg.ID
				go func() {
					if err := run(); err != nil {
						_ = s.conn.ReplyError(id, JSONRPCInternalError, err.Error())
					}
				}()
			}
			continue
		}
		if err := s.handle(ctx, msg); err != nil {
			_ = s.conn.ReplyError(msg.ID, JSONRPCInternalError, err.Error())
		}
	}
}

func (s *Server) Close() {
	s.mu.Lock()
	sessions := s.sessions
	s.sessions = make(map[string]*acpSession)
	s.mu.Unlock()
	if s.conn != nil {
		s.conn.Close()
	}
	for _, sess := range sessions {
		if s.isV2() {
			s.discardV2Streams(sess.id)
			if done := sess.cancelV2Work(); done != nil {
				<-done
			}
		}
		sess.close()
	}
}

func (s *Server) handle(ctx context.Context, msg jsonrpcMessage) error {
	if s.isV2() {
		switch msg.Method {
		case "session/resume":
			return s.handleV2Resume(ctx, msg)
		case "session/close":
			return s.handleV2Close(msg)
		case MethodSessionLoad, MethodSessionSetMode:
			return s.conn.ReplyError(msg.ID, JSONRPCMethodNotFound, "method not found: "+msg.Method)
		}
	}
	switch msg.Method {
	case MethodPostEvent:
		if err := s.requireInitialized(); err != nil {
			return err
		}
		var p PostEventParams
		if err := decodeParams(msg.Params, &p); err != nil {
			return err
		}
		id, err := s.postEvent(ctx, p)
		if err != nil {
			return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
		}
		return s.conn.Reply(msg.ID, map[string]string{"eventId": id})
	case MethodInitialize:
		return s.handleInitialize(msg)
	case MethodAuthenticate:
		return s.conn.Reply(msg.ID, map[string]any{})
	case MethodSessionNew:
		return s.handleSessionNew(ctx, msg)
	case MethodSessionList:
		return s.handleSessionList(ctx, msg)
	case MethodSessionLoad:
		return s.handleSessionLoad(ctx, msg)
	case MethodSessionPrompt:
		return s.handleSessionPrompt(ctx, msg)
	case MethodSessionCancel:
		return s.handleSessionCancel(msg)
	case MethodSessionSetMode:
		return s.handleSessionSetMode(msg)
	case MethodSessionSetConfigOption:
		return s.handleSessionSetConfigOption(msg)
	default:
		return s.conn.ReplyError(msg.ID, JSONRPCMethodNotFound, "method not found: "+msg.Method)
	}
}

func (s *Server) handleInitialize(msg jsonrpcMessage) error {
	var params InitializeParams
	if err := decodeParams(msg.Params, &params); err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
	}
	if params.ProtocolVersion < 0 {
		return s.replyErrorData(msg, v2UnsupportedVersion, "unsupported protocol version", map[string]any{"requested": params.ProtocolVersion, "supported": []int{1, 2}})
	}
	if params.ProtocolVersion >= 2 {
		return s.initializeV2(msg)
	}
	s.mu.Lock()
	if s.isV2() {
		s.mu.Unlock()
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidRequest, "connection already initialized with ACP v2")
	}
	s.initialized = true
	s.clientCapabilities = params.ClientCapabilities
	s.mu.Unlock()
	result := InitializeResult{
		ProtocolVersion: ProtocolVersion,
		AgentInfo: ImplementationInfo{
			Name:    "solcode",
			Title:   "solcode",
			Version: s.version,
		},
		AgentCapabilities: AgentCapabilities{
			LoadSession: true,
			SessionCapabilities: SessionCapabilities{
				List:      &struct{}{},
				Subagents: &SubagentCapabilities{},
				SystemPrompt: &SystemPromptCapabilities{
					Mode: SystemPromptModes{Override: &struct{}{}},
				},
			},
			MCPCapabilities: MCPCapabilities{HTTP: true},
			PromptCapabilities: PromptCapabilities{
				Image:           true,
				Audio:           true,
				Video:           true,
				EmbeddedContext: true,
			},
		},
	}
	return s.conn.Reply(msg.ID, result)
}

func (s *Server) handleSessionNew(ctx context.Context, msg jsonrpcMessage) error {
	if err := s.requireInitialized(); err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidRequest, err.Error())
	}
	var params SessionNewParams
	if err := decodeParams(msg.Params, &params); err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
	}
	mcpServers, err := parseMCPServers(params.MCPServers)
	if err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
	}
	if err := validateSystemPrompt(params.SystemPrompt); err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
	}
	if s.isV2() && !filepath.IsAbs(params.Cwd) {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, "cwd must be an absolute path")
	}
	id := s.nextSessionID()
	sess, err := s.createSession(ctx, id, params.Cwd, mcpServers, params.SystemPrompt)
	if err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInternalError, err.Error())
	}
	if err := sess.initializeNewSessionMemory(ctx); err != nil {
		sess.close()
		s.removeSession(sess.id)
		return s.conn.ReplyError(msg.ID, JSONRPCInternalError, err.Error())
	}
	sess.mu.Lock()
	err = sess.saveConfigLocked(sess.cfg)
	sess.mu.Unlock()
	if err != nil {
		sess.close()
		s.removeSession(sess.id)
		return s.conn.ReplyError(msg.ID, JSONRPCInternalError, "could not save initial session configuration: "+err.Error())
	}
	if s.isV2() {
		if err := s.conn.Reply(msg.ID, v2SessionResult{SessionID: sess.id, ConfigOptions: v2ConfigOptions(sess.configOptions()), AvailableCommands: s.v2Commands(sess)}); err != nil {
			return err
		}
		return s.ensureSessionTriggers(sess)
	}
	if err := s.conn.Reply(msg.ID, SessionNewResult{
		ConfigOptions: sess.configOptions(),
		SessionID:     sess.id,
		Modes:         modeState(sess.application.Permissions.Mode()),
	}); err != nil {
		return err
	}
	// A client generally does not register the session until it receives this
	// response. Publish command completion metadata only afterwards.
	s.emitSessionBootstrap(sess)
	return s.ensureSessionTriggers(sess)
}

// initializeNewSessionMemory applies the ACP new-session default, including
// recovery when only a configuration record exists. Persist the pending bootstrap
// because saving this metadata makes the first prompt see an existing session.
func (sess *acpSession) initializeNewSessionMemory(ctx context.Context) error {
	if sess.application.Sessions == nil {
		return nil
	}
	// The application factory may already own the session lock. Do not acquire
	// it again: the session manager rejects even same-owner duplicate acquires.
	current, err := sess.application.Sessions.LoadOrCreate(ctx, session.SessionID(sess.persistID()), sess.workDir, sess.cfg.Model)
	if err != nil {
		return fmt.Errorf("initialize session memory: %w", err)
	}
	if current.Metadata.CrossSessionMemory != nil {
		return nil // Respect an explicit choice; do not re-arm a consumed bootstrap.
	}
	enabled := true
	current.Metadata.CrossSessionMemory = &enabled
	current.Metadata.MemoryBootstrapPending = true
	if err := sess.application.Sessions.Save(ctx, current); err != nil {
		return fmt.Errorf("save session memory preference: %w", err)
	}
	return nil
}

func (s *Server) handleSessionList(ctx context.Context, msg jsonrpcMessage) error {
	if err := s.requireInitialized(); err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidRequest, err.Error())
	}
	var params struct {
		Cwd    string `json:"cwd"`
		Cursor string `json:"cursor"`
	}
	if err := decodeParams(msg.Params, &params); err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
	}
	cfg := s.cfg
	if params.Cwd != "" {
		if !filepath.IsAbs(params.Cwd) {
			return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, "cwd must be an absolute path")
		}
		applyWorkDir(&cfg, params.Cwd)
	} else {
		// The singleton startup directory is not the project of this connection.
		s.mu.Lock()
		roots := make([]*acpSession, 0, len(s.sessions))
		for _, root := range s.sessions {
			roots = append(roots, root)
		}
		s.mu.Unlock()
		known := false
		for _, root := range roots {
			root.mu.Lock()
			projectConfig, workDir := root.cfg, root.workDir
			root.mu.Unlock()
			if !filepath.IsAbs(workDir) || (known && !session.SameWorkDir(cfg.WorkDir, workDir)) {
				return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, "cwd is required when the connection project is unknown or ambiguous")
			}
			if !known {
				cfg = projectConfig
				cfg.WorkDir = workDir
				known = true
			}
		}
		if !known {
			return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, "cwd is required before opening a project session")
		}
	}
	if cfg.Session.Dir == "" {
		cfg.Session.Dir = config.DefaultSessionDir(cfg.WorkDir)
	}
	entries, err := session.NewFileStore(cfg.Session.Dir).ListSummaries(ctx)
	if err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInternalError, err.Error())
	}
	var metas []session.Metadata
	for _, saved := range entries {
		if saved.HasSubagent || !session.SameWorkDir(saved.Metadata.WorkDir, cfg.WorkDir) {
			continue
		}
		if !saved.HasMessages {
			// An accepted ACP v2 prompt can be replayable before the first transcript checkpoint.
			prompts, _ := readV2Prompts(cfg.Session.Dir, string(saved.Metadata.ID))
			if len(prompts) == 0 {
				continue
			}
		}
		metas = append(metas, saved.Metadata)
	}
	sort.SliceStable(metas, func(i, j int) bool { return metas[i].UpdatedAt.After(metas[j].UpdatedAt) })
	type listedSession struct {
		SessionID session.SessionID `json:"sessionId"`
		Cwd       string            `json:"cwd"`
		Title     string            `json:"title,omitempty"`
		UpdatedAt time.Time         `json:"updatedAt,omitempty"`
	}
	sessions := make([]listedSession, 0, len(metas))
	for _, meta := range metas {
		sessions = append(sessions, listedSession{meta.ID, meta.WorkDir, meta.Title, meta.UpdatedAt})
	}
	offset := 0
	if params.Cursor != "" {
		var err error
		offset, err = strconv.Atoi(params.Cursor)
		if err != nil || offset < 0 || offset > len(sessions) {
			return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, "invalid session list cursor")
		}
	}
	const pageSize = 100
	end := min(offset+pageSize, len(sessions))
	result := map[string]any{"sessions": sessions[offset:end]}
	if end < len(sessions) {
		result["nextCursor"] = strconv.Itoa(end)
	}
	return s.conn.Reply(msg.ID, result)
}

func (s *Server) handleSessionLoad(ctx context.Context, msg jsonrpcMessage) error {
	if err := s.requireInitialized(); err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidRequest, err.Error())
	}
	var params SessionLoadParams
	if err := decodeParams(msg.Params, &params); err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, "sessionId is required")
	}
	mcpServers, err := parseMCPServers(params.MCPServers)
	if err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
	}
	if err := validateSystemPrompt(params.SystemPrompt); err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
	}
	sess, err := s.createSession(ctx, params.SessionID, params.Cwd, mcpServers, params.SystemPrompt)
	if err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInternalError, err.Error())
	}
	if err := s.replayPersistedHistory(ctx, sess, true); err != nil {
		sess.close()
		s.removeSession(sess.id)
		if session.IsNotFound(err) {
			return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
		}
		return s.conn.ReplyError(msg.ID, JSONRPCInternalError, err.Error())
	}
	if err := s.conn.Reply(msg.ID, SessionLoadResult{Modes: modeState(sess.application.Permissions.Mode()), ConfigOptions: sess.configOptions()}); err != nil {
		return err
	}
	s.emitSessionBootstrap(sess)
	return s.ensureSessionTriggers(sess)
}

func (s *Server) handleSessionPrompt(ctx context.Context, msg jsonrpcMessage) error {
	run, err := s.prepareSessionPrompt(ctx, msg)
	if err != nil || run == nil {
		return err
	}
	return run()
}

func (s *Server) prepareSessionPrompt(ctx context.Context, msg jsonrpcMessage) (func() error, error) {
	if err := s.requireInitialized(); err != nil {
		return nil, s.conn.ReplyError(msg.ID, JSONRPCInvalidRequest, err.Error())
	}
	if s.isV2() {
		return s.prepareV2Prompt(ctx, msg)
	}
	var params SessionPromptParams
	if err := decodeParams(msg.Params, &params); err != nil {
		return nil, s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
	}
	sess := s.getSession(params.SessionID)
	if sess == nil {
		return nil, s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, "unknown session")
	}
	for _, block := range params.Prompt {
		if block.Type == "skill" {
			return nil, s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, "ACP v1 skills must be invoked with /name text commands")
		}
	}
	prompt := promptToText(params.Prompt, sess.workDir)
	if prompt == "" {
		return nil, s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, "prompt is required")
	}

	if err := sess.applyPendingConfig(); err != nil {
		return nil, s.conn.ReplyError(msg.ID, JSONRPCInternalError, err.Error())
	}
	runCtx, cancel := conversationContext(ctx, s.timeout)
	if !sess.beginPrompt(runCtx, cancel) {
		cancel()
		return nil, s.conn.ReplyError(msg.ID, JSONRPCInvalidRequest, "session is already prompting")
	}
	msg.Params = nil // Release inline attachment data before starting the turn.
	return func() error {
		return s.runSessionPrompt(runCtx, msg, sess, prompt, false)
	}, nil
}

func (s *Server) runSessionPrompt(runCtx context.Context, msg jsonrpcMessage, sess *acpSession, prompt string, inlineSkill bool) error {
	ended := false
	endPrompt := func() {
		if !ended {
			sess.endPrompt()
			ended = true
		}
	}
	defer endPrompt()

	finish := func(stop string, err error) error {
		if s.isV2() {
			s.finishV2Prompt(sess, stop, err)
			ended = true
			return nil
		}
		endPrompt()
		if len(msg.ID) == 0 {
			s.emitUpdate(sess.id, SessionUpdate{SessionUpdate: "status_update", Message: stop})
			return err
		}
		if err != nil && stop != StopReasonCancelled {
			return s.conn.ReplyError(msg.ID, JSONRPCInternalError, err.Error())
		}
		return s.conn.Reply(msg.ID, SessionPromptResult{StopReason: stop})
	}
	if s.isV2() && runCtx.Err() != nil {
		return finish(stopReason(runCtx, agent.AgentResult{}, runCtx.Err()), runCtx.Err())
	}
	if !inlineSkill {
		if handled, stop, err := s.handleSlashCommand(runCtx, sess, prompt); handled {
			if stop == "" {
				stop = StopReasonEndTurn
			}
			return finish(stop, err)
		}
		var err error
		prompt, err = sess.expandSkillCommand(prompt)
		if err != nil {
			return finish(StopReasonRefusal, err)
		}
		runCtx, prompt, err = app.PrepareSwarmPrompt(runCtx, prompt, sess.workDir)
		if err != nil {
			return finish(StopReasonRefusal, err)
		}
	}
	if err := s.ensureSessionTriggers(sess); err != nil {
		return finish(StopReasonRefusal, err)
	}
	runPrompt := s.runPrompt
	if runPrompt == nil {
		runPrompt = defaultPromptFunc
	}
	if event, ok := trigger.Current(runCtx); ok && event.Source != "user" {
		runPrompt = func(ctx context.Context, application *app.App, _ string, _ string, _ string, maxTurns int, _ StreamEmitter) (agent.AgentResult, error) {
			return application.RunSessionTrigger(ctx, event, maxTurns)
		}
	}
	result, err := runPrompt(runCtx, sess.application, sess.persistID(), prompt, sess.workDir, s.maxTurns, StreamEmitter{
		Text:     func(text string) { s.emitText(sess, "agent_message_chunk", text) },
		Thinking: func(text string) { s.emitText(sess, "agent_thought_chunk", text) },
		ToolStart: func(name string, input json.RawMessage, toolUseID string) {
			s.emitToolStart(sess, name, input, toolUseID)
		},
		ToolDone: func(name string, output string, isError bool, toolUseID string) {
			s.emitToolDone(sess, name, output, isError, toolUseID)
		},
		Usage: func(usage engine.Usage) {
			s.emitUpdate(sess.id, SessionUpdate{SessionUpdate: "usage_update", Usage: usageUpdate(usage)})
		},
		Status: func(status string) {
			s.emitUpdate(sess.id, SessionUpdate{SessionUpdate: "status_update", Message: status})
		},
		AgentProgress: func(event tool.AgentProgressEvent) {
			s.emitAgentProgress(sess, event)
		},
	})
	stop := stopReason(runCtx, result, err)
	if s.isV2() && err == nil && stop == StopReasonRefusal && result.Error != "" {
		err = errors.New(result.Error)
	}
	return finish(stop, err)
}

func (s *Server) handleSessionCancel(msg jsonrpcMessage) error {
	var params SessionCancelParams
	if err := decodeParams(msg.Params, &params); err != nil {
		if len(msg.ID) == 0 {
			return nil
		}
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
	}
	sess := s.getSession(params.SessionID)
	if sess != nil {
		if sess.application != nil {
			_ = sess.application.CancelSessionTriggers(sess.persistID(), sess.workDir)
		}
		sess.cancelPrompt()
	} else if s.isV2() && len(msg.ID) != 0 {
		return s.v2UnknownSession(msg, params.SessionID)
	}
	if len(msg.ID) == 0 {
		return nil
	}
	return s.conn.Reply(msg.ID, map[string]any{})
}

func (s *Server) handleSessionSetMode(msg jsonrpcMessage) error {
	var params SessionSetModeParams
	if err := decodeParams(msg.Params, &params); err != nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, err.Error())
	}
	sess := s.getSession(params.SessionID)
	if sess == nil {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, "unknown session")
	}
	if !permission.IsSupportedMode(permission.Mode(params.ModeID)) {
		return s.conn.ReplyError(msg.ID, JSONRPCInvalidParams, "invalid mode")
	}
	next := permission.NormalizeMode(permission.Mode(params.ModeID))
	sess.mu.Lock()
	defer sess.mu.Unlock()
	options, err := sess.setConfigOptionLocked("mode", string(next))
	if err != nil {
		return s.conn.ReplyError(msg.ID, configErrorCode(err), err.Error())
	}
	s.emitUpdate(sess.id, SessionUpdate{SessionUpdate: "current_mode_update", CurrentModeID: string(next)})
	s.emitUpdate(sess.id, SessionUpdate{SessionUpdate: "config_option_update", ConfigOptions: options})
	return s.conn.Reply(msg.ID, map[string]any{})
}

func (sess *acpSession) setMode(next permission.Mode) error {
	if !permission.IsSupportedMode(next) {
		return invalidConfigError("unsupported mode %q", next)
	}
	_, err := sess.setConfigOption("mode", string(permission.NormalizeMode(next)))
	return err
}

func defaultPromptFunc(ctx context.Context, application *app.App, sessionID, prompt, workDir string, maxTurns int, _ StreamEmitter) (agent.AgentResult, error) {
	if application == nil {
		return agent.AgentResult{}, fmt.Errorf("app is nil")
	}
	return application.RunPromptWithSession(ctx, sessionID, prompt, workDir, maxTurns)
}

func (s *Server) createSession(ctx context.Context, id, cwd string, mcpServers []config.MCPServerConfig, systemPrompt *SystemPrompt) (*acpSession, error) {
	cfg := s.cfg
	applySystemPrompt(&cfg, systemPrompt)
	if cwd = strings.TrimSpace(cwd); cwd != "" {
		applyWorkDir(&cfg, cwd)
	}
	baseMCPServers := cloneMCPServers(cfg.MCP.Servers)
	if len(cfg.MCPServers) > 0 {
		baseMCPServers = cloneMCPServers(cfg.MCPServers)
	}
	cfg.MCP.Servers = mergeMCPServers(baseMCPServers, mcpServers)
	cfg.MCPServers = cloneMCPServers(cfg.MCP.Servers)
	clientMCPNames := make(map[string]bool, len(mcpServers))
	for _, server := range mcpServers {
		clientMCPNames[server.Name] = true
	}
	if id == "" {
		id = s.nextSessionID()
	}
	cfg.Session.DefaultSession = id
	if cfg.Session.Dir == "" {
		cfg.Session.Dir = config.DefaultSessionDir(cfg.WorkDir)
	}

	s.mu.Lock()
	subagentsEnabled := s.isV2() || supportsSubagents(s.clientCapabilities.Subagents)
	terminalEnabled := s.clientCapabilities.Terminal
	fsCapabilities := FSClientCapabilities{}
	if s.clientCapabilities.FS != nil {
		fsCapabilities = *s.clientCapabilities.FS
	}
	s.mu.Unlock()
	sess := &acpSession{
		id:                 id,
		diskID:             id,
		workDir:            cfg.WorkDir,
		cfg:                cfg,
		toolCalls:          make(map[string]string),
		toolCallsByID:      make(map[string]string),
		lastToolInput:      make(map[string]json.RawMessage),
		fsCapabilities:     fsCapabilities,
		clientMCPNames:     clientMCPNames,
		baseMCPServers:     baseMCPServers,
		agentToolCalls:     make(map[string]string),
		agentProgressLines: make(map[string][]string),
		subagentsEnabled:   subagentsEnabled,
		subagents:          make(map[string]*acpSubagent),
	}

	cfg = cfg.WithModelEffort(cfg.Effort)
	application, cfg, err := s.newApp(cfg,
		app.WithTextFileSystem(s.textFileSystem(id, fsCapabilities)),
		app.WithTerminalRunner(s.terminalRunner(sess, terminalEnabled)),
		app.WithStreamCallbacks(
			func(text string) { s.emitText(sess, "agent_message_chunk", text) },
			func(text string) { s.emitText(sess, "agent_thought_chunk", text) },
		),
		app.WithToolCallbacks(
			func(name string, input json.RawMessage, toolUseID string) {
				s.emitToolStart(sess, name, input, toolUseID)
			},
			func(name string, output string, isError bool, toolUseID string) {
				s.emitToolDone(sess, name, output, isError, toolUseID)
			},
		),
		app.WithUsageCallback(func(usage engine.Usage) {
			s.emitUpdate(sess.id, SessionUpdate{
				SessionUpdate: "usage_update",
				Usage:         usageUpdate(usage),
			})
		}),
		app.WithStatusCallback(func(status string) {
			s.emitUpdate(sess.id, SessionUpdate{
				SessionUpdate: "status_update",
				Message:       status,
			})
		}),
		app.WithAgentProgressCallback(func(event tool.AgentProgressEvent) {
			s.emitAgentProgress(sess, event)
		}),
		app.WithModeChangeHandler(func(mode permission.Mode) error {
			sess.mu.Lock()
			defer sess.mu.Unlock()
			mode = permission.NormalizeMode(mode)
			options, err := sess.setConfigOptionLocked("mode", string(mode))
			if err != nil {
				return err
			}
			s.emitUpdate(sess.id, SessionUpdate{SessionUpdate: "current_mode_update", CurrentModeID: string(mode)})
			s.emitUpdate(sess.id, SessionUpdate{SessionUpdate: "config_option_update", ConfigOptions: options})
			return nil
		}),
		app.WithAskUserCallback(func(ctx context.Context, params tool.AskUserParams) (map[string]string, error) {
			return s.askUser(ctx, sess, params)
		}),
	)
	if err != nil {
		return nil, err
	}
	if err := application.SessionStart(ctx, id, cfg.WorkDir); err != nil {
		_ = application.Close()
		return nil, err
	}
	sess.cfg = cfg
	sess.application = application
	application.Permissions.SetAskFunc(func(toolName, description string) bool {
		return s.requestPermission(sess, toolName, description)
	})

	s.mu.Lock()
	if existing := s.sessions[id]; existing != nil {
		s.mu.Unlock()
		application.Close()
		return nil, fmt.Errorf("session %q is already open", id)
	}
	s.sessions[id] = sess
	s.mu.Unlock()
	if s.isV2() {
		s.registerV2Stream(id, "")
	}
	return sess, nil
}

func (s *Server) replayPersistedHistory(ctx context.Context, sess *acpSession, required bool) error {
	loaded, err := s.loadPersistedSession(ctx, sess, required)
	if err != nil || loaded == nil {
		return err
	}
	if err := sess.loadV2Prompts(); err != nil {
		return err
	}
	s.replayV2History(sess, loaded)
	sess.mu.Lock()
	sess.schedulePromptReleaseLocked()
	sess.mu.Unlock()
	if u := sessionUsageUpdate(ctx, sess.application, loaded, sess.cfg.MaxContextTokens); u != nil {
		s.emitUpdate(sess.id, SessionUpdate{SessionUpdate: "usage_update", Usage: u})
	}
	return s.replayPersistedSubagents(ctx, sess)
}

func (s *Server) loadPersistedSession(ctx context.Context, sess *acpSession, required bool) (*session.Session, error) {
	if sess == nil || sess.application == nil || sess.application.Sessions == nil {
		if required {
			id := ""
			if sess != nil {
				id = sess.id
			}
			return nil, session.NotFoundError{ID: session.SessionID(id)}
		}
		return nil, nil
	}
	loaded, err := sess.application.Sessions.Load(ctx, session.SessionID(sess.id))
	if err != nil {
		if !required && session.IsNotFound(err) {
			return nil, nil
		}
		if !session.IsNotFound(err) || sess.configStatePath() == "" {
			return nil, err
		}
		// Before the first prompt, older ACP sessions may have saved only
		// configuration. Require that durable record before recovering an
		// empty transcript; an unknown ID must still fail to load.
		data, configErr := os.ReadFile(sess.configStatePath())
		if configErr != nil {
			if os.IsNotExist(configErr) {
				return nil, err
			}
			return nil, fmt.Errorf("read session configuration: %w", configErr)
		}
		var saved savedSessionConfig
		if err := json.Unmarshal(data, &saved); err != nil {
			return nil, fmt.Errorf("invalid saved session configuration: %w", err)
		}
		if !session.SameWorkDir(saved.WorkDir, sess.workDir) {
			return nil, session.NotFoundError{ID: session.SessionID(sess.id)}
		}
	}
	if loaded != nil && !session.SameWorkDir(loaded.Metadata.WorkDir, sess.workDir) {
		return nil, session.NotFoundError{ID: session.SessionID(sess.id)}
	}
	if err := sess.restoreConfig(ctx); err != nil {
		return nil, err
	}
	if loaded == nil {
		// Persist only after validating the saved configuration. Retain the
		// new-session memory bootstrap for the first actual prompt.
		if err := sess.initializeNewSessionMemory(ctx); err != nil {
			return nil, err
		}
		loaded, err = sess.application.Sessions.Load(ctx, session.SessionID(sess.id))
		if err != nil {
			return nil, err
		}
	}
	// A restored transcript may predate a configuration save or come from
	// another provider with the same model ID. Never trust opaque signatures
	// without provider provenance, including after a process restart.
	sess.application.Engine.InvalidateReasoningHistory()
	sess.application.SanitizeLoadedSession(loaded)
	return loaded, nil
}

func (s *Server) emitSessionBootstrap(sess *acpSession) {
	if sess == nil {
		return
	}
	s.emitAvailableCommands(sess)
	if sess.application != nil && sess.application.Permissions != nil {
		s.emitUpdate(sess.id, SessionUpdate{
			SessionUpdate: "current_mode_update",
			CurrentModeID: string(sess.application.Permissions.Mode()),
		})
	}
	s.emitConfigOptions(sess)
	sess.mu.Lock()
	notices := append([]string(nil), sess.configNotices...)
	sess.configNotices = nil
	sess.mu.Unlock()
	for _, notice := range notices {
		s.emitText(sess, "agent_message_chunk", "Session configuration adjusted: "+notice+"\n")
	}
	// Publish TUI-aligned context occupancy (used=estimate, size=cfg limit).
	s.emitSessionUsage(context.Background(), sess)
}

// emitSessionUsage sends usage_update using the same occupancy numbers as the TUI footer.
func (s *Server) emitSessionUsage(ctx context.Context, sess *acpSession) {
	if s == nil || sess == nil || sess.application == nil {
		return
	}
	var current *session.Session
	if sess.application.Sessions != nil {
		if loaded, err := sess.application.Sessions.Load(ctx, session.SessionID(sess.persistID())); err == nil {
			current = loaded
		}
	}
	sess.mu.Lock()
	maxCtx := int64(0)
	if sess.cfg.MaxContextTokens > 0 {
		maxCtx = sess.cfg.MaxContextTokens
	} else {
		maxCtx = sess.application.Config.MaxContextTokens
	}
	sess.mu.Unlock()
	if current == nil {
		// Empty session: still report the window size so clients can render the meter.
		s.emitUpdate(sess.id, SessionUpdate{
			SessionUpdate: "usage_update",
			Usage:         usageUpdateFromSession(0, maxCtx),
		})
		return
	}
	if u := sessionUsageUpdate(ctx, sess.application, current, maxCtx); u != nil {
		s.emitUpdate(sess.id, SessionUpdate{SessionUpdate: "usage_update", Usage: u})
	}
}

func (s *Server) emitText(sess *acpSession, kind, text string) {
	if sess == nil || text == "" {
		return
	}
	content := ContentBlock{Type: "text", Text: text}
	s.emitUpdate(sess.id, SessionUpdate{SessionUpdate: kind, Content: &content})
}

func (s *Server) emitToolStart(sess *acpSession, name string, input json.RawMessage, toolUseID string) {
	if sess == nil {
		return
	}
	id := strings.TrimSpace(toolUseID)
	if id == "" {
		id = s.nextToolCallID()
	}
	title, displayInput := toolActivity(name, input)
	sess.mu.Lock()
	if sess.toolCallsByID == nil {
		sess.toolCallsByID = make(map[string]string)
	}
	sess.toolCalls[name] = id
	sess.toolCallsByID[id] = id
	if title != name {
		if sess.toolTitles == nil {
			sess.toolTitles = make(map[string]string)
		}
		sess.toolTitles[id] = title
	}
	if toolUseID != "" && toolUseID != id {
		sess.toolCallsByID[toolUseID] = id
	}
	// Cache last input so permission prompts can attach the same diff preview.
	if sess.lastToolInput == nil {
		sess.lastToolInput = make(map[string]json.RawMessage)
	}
	if len(input) > 0 {
		sess.lastToolInput[name] = append(json.RawMessage(nil), input...)
	}
	workDir := sess.workDir
	sess.mu.Unlock()
	diffs, locations := toolCallDiffs(name, input, workDir)
	s.emitUpdate(sess.id, SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    id,
		Title:         title,
		Kind:          toolKind(name),
		Status:        ToolCallInProgress,
		RawInput:      displayInput,
		ToolContent:   diffs,
		Locations:     locations,
	})
}

func (s *Server) emitToolDone(sess *acpSession, name, output string, isError bool, toolUseID string) {
	if sess == nil {
		return
	}
	sess.mu.Lock()
	id := strings.TrimSpace(toolUseID)
	if id == "" {
		id = sess.toolCalls[name]
	} else if mapped := sess.toolCallsByID[id]; mapped != "" {
		id = mapped
	}
	input := append(json.RawMessage(nil), sess.lastToolInput[name]...)
	terminals := append([]ToolCallContent(nil), sess.toolTerminals[id]...)
	delete(sess.toolTerminals, id)
	title := sess.toolTitles[id]
	delete(sess.toolTitles, id)
	if title == "" {
		title = name
	}
	delete(sess.toolCalls, name)
	delete(sess.lastToolInput, name)
	delete(sess.toolCallsByID, id)
	if toolUseID != "" {
		delete(sess.toolCallsByID, toolUseID)
	}
	sess.mu.Unlock()
	if id == "" {
		id = s.nextToolCallID()
	}
	status := ToolCallCompleted
	if isError {
		status = ToolCallFailed
	}
	raw, _ := json.Marshal(map[string]string{"output": output})
	toolContent, locations := toolOutputContent(name, output, isError)
	toolContent = append(terminals, toolContent...)
	s.emitUpdate(sess.id, SessionUpdate{
		SessionUpdate: "tool_call_update",
		ToolCallID:    id,
		Title:         title,
		Kind:          toolKind(name),
		Status:        status,
		RawOutput:     raw,
		ToolContent:   toolContent,
		Locations:     locations,
	})
	if name == tool.TodoWriteToolName && !isError {
		s.emitPlanUpdate(sess, input)
	}
}

func (s *Server) emitAgentProgress(sess *acpSession, event tool.AgentProgressEvent) {
	if sess == nil {
		return
	}
	if sess.subagentsEnabled {
		s.emitSubagentProgress(sess, event)
		return
	}
	// Streaming child text must never leak into the legacy parent tool card.
	if event.Kind == "text_delta" || event.Kind == "thinking_delta" {
		return
	}
	agentKey := strings.TrimSpace(event.AgentID)
	if agentKey == "" {
		agentKey = strings.TrimSpace(event.TaskID)
	}
	if agentKey == "" {
		agentKey = "subagent"
	}
	// The legacy card is created by the provisional tool event; the
	// coordinator confirmation must not append a second "started" line.
	if event.Kind == "started" && !event.Pending {
		sess.mu.Lock()
		exists := sess.agentToolCalls[agentKey] != ""
		sess.mu.Unlock()
		if exists {
			return
		}
	}
	label := strings.TrimSpace(event.Description)
	if label == "" {
		label = strings.TrimSpace(event.TaskID)
	}
	if label == "" {
		label = agentKey
	}
	title := label
	line := ""
	status := ToolCallInProgress
	switch strings.ToLower(strings.TrimSpace(event.Kind)) {
	case "started":
		line = "started"
	case "retry":
		line = strings.TrimSpace(event.Output)
		if line == "" {
			line = "retrying"
		}
	case "tool_start":
		line = "→ " + event.ToolName
		if event.ToolName != "" {
			title = label + " · " + event.ToolName
		}
	case "tool_done":
		if event.IsError {
			line = event.ToolName + " failed"
		} else {
			line = event.ToolName + " done"
		}
		if summary := oneLine(event.Output); summary != "" {
			line += ": " + truncateRunes(summary, 120)
		}
	case "completed", "failed", "cancelled", "canceled":
		line = event.Kind
		if summary := oneLine(event.Output); summary != "" {
			line += ": " + truncateRunes(summary, 160)
		}
		status = ToolCallCompleted
		if event.IsError || event.Kind == "failed" {
			status = ToolCallFailed
		}
	default:
		line = strings.TrimSpace(event.Output)
		if line == "" {
			line = event.Kind
		}
	}

	id := s.ensureAgentToolCall(sess, agentKey, title, ToolCallInProgress, nil)
	sess.mu.Lock()
	if sess.agentProgressLines == nil {
		sess.agentProgressLines = make(map[string][]string)
	}
	lines := append(append([]string{}, sess.agentProgressLines[id]...), line)
	if len(lines) > 40 {
		lines = lines[len(lines)-40:]
	}
	sess.agentProgressLines[id] = lines
	body := strings.Join(lines, "\n")
	terminals := append([]ToolCallContent(nil), sess.toolTerminals[id]...)
	if status == ToolCallCompleted || status == ToolCallFailed {
		delete(sess.agentToolCalls, agentKey)
		delete(sess.agentProgressLines, id)
		delete(sess.toolTerminals, id)
	}
	sess.mu.Unlock()

	raw, _ := json.Marshal(map[string]string{"output": body})
	s.emitUpdate(sess.id, SessionUpdate{
		SessionUpdate: "tool_call_update",
		ToolCallID:    id,
		Title:         title,
		Kind:          "think",
		Status:        status,
		RawOutput:     raw,
		ToolContent:   append(terminals, ToolCallContent{Type: "content", Content: &ContentBlock{Type: "text", Text: body}}),
	})
}

func (s *Server) ensureAgentToolCall(sess *acpSession, agentKey, title, status string, input json.RawMessage) string {
	sess.mu.Lock()
	if sess.agentToolCalls == nil {
		sess.agentToolCalls = make(map[string]string)
	}
	id := sess.agentToolCalls[agentKey]
	if id == "" {
		id = s.nextToolCallID()
		sess.agentToolCalls[agentKey] = id
		sess.mu.Unlock()
		s.emitUpdate(sess.id, SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    id,
			Title:         title,
			Kind:          "think",
			Status:        status,
			RawInput:      input,
		})
		return id
	}
	sess.mu.Unlock()
	return id
}

func oneLine(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if limit <= 0 || len(runes) <= limit {
		return value
	}
	if limit <= 1 {
		return string(runes[:limit])
	}
	return string(runes[:limit-1]) + "…"
}

func (s *Server) emitPlanUpdate(sess *acpSession, input json.RawMessage) {
	if sess == nil || len(input) == 0 {
		return
	}
	var params tool.TodoWriteParams
	if err := json.Unmarshal(input, &params); err != nil {
		return
	}
	entries := make([]PlanEntry, 0, len(params.Todos))
	allCompleted := len(params.Todos) > 0
	for _, todo := range params.Todos {
		entries = append(entries, PlanEntry{
			Content:  todo.Content,
			Priority: todo.Priority,
			Status:   todo.Status,
		})
		if todo.Status != "completed" {
			allCompleted = false
		}
	}
	// TodoWrite clears its persisted list once every item is completed; mirror
	// that final state so clients replace their displayed plan with an empty one.
	if allCompleted {
		entries = []PlanEntry{}
	}
	s.emitUpdate(sess.id, SessionUpdate{SessionUpdate: "plan", PlanEntries: entries})
}

func (s *Server) requestPermission(sess *acpSession, toolName, description string) bool {
	if sess == nil || s.conn == nil {
		return false
	}
	sess.mu.Lock()
	promptCtx := sess.promptCtx
	id := sess.toolCalls[toolName]
	input := sess.lastToolInput[toolName]
	workDir := sess.workDir
	sess.mu.Unlock()
	if promptCtx == nil || promptCtx.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(promptCtx, 5*time.Minute)
	defer cancel()
	if id == "" {
		id = s.nextToolCallID()
	}

	content := []ToolCallContent{{
		Type:    "content",
		Content: &ContentBlock{Type: "text", Text: description},
	}}
	var locations []ToolCallLocation
	if diffs, locs := toolCallDiffs(toolName, input, workDir); len(diffs) > 0 || len(locs) > 0 {
		content = append(content, diffs...)
		locations = locs
	}

	options := defaultPermissionOptions()
	var result RequestPermissionResult
	err := s.callPermission(ctx, RequestPermissionParams{
		SessionID: sess.id,
		ToolCall: ToolCallUpdate{
			ToolCallID: id,
			Title:      toolName,
			Kind:       toolKind(toolName),
			Status:     ToolCallPending,
			RawInput:   input,
			Content:    content,
			Locations:  locations,
		},
		Options: options,
	}, &result)
	if err != nil {
		log.Printf("acp permission request failed: %v", err)
		return false
	}
	// Call may select a response when both it and cancellation are ready.
	// Never let a late allow (especially allow_always) survive cancellation.
	if ctx.Err() != nil || result.Outcome.Outcome != "selected" {
		return false
	}
	switch result.Outcome.OptionID {
	case PermissionAllowAlways:
		if sess.application != nil && sess.application.Permissions != nil {
			sess.application.Permissions.AllowTool(toolName)
		}
		return true
	case PermissionAllowOnce:
		return true
	case PermissionRejectAlways:
		if sess.application != nil && sess.application.Permissions != nil {
			sess.application.Permissions.DenyTool(toolName)
		}
		return false
	default:
		return false
	}
}

func (s *Server) askUser(ctx context.Context, sess *acpSession, params tool.AskUserParams) (map[string]string, error) {
	answers := make(map[string]string, len(params.Questions))
	for i, question := range params.Questions {
		options := make([]PermissionOption, 0, len(question.Options)+1)
		for _, option := range question.Options {
			options = append(options, PermissionOption{
				OptionID: option.Label,
				Name:     option.Label,
				Kind:     "allow_once",
			})
		}
		if len(options) == 0 {
			options = defaultPermissionOptions()
		}
		header := strings.TrimSpace(question.Header)
		if header == "" {
			header = fmt.Sprintf("question-%d", i+1)
		}
		var result RequestPermissionResult
		err := s.callPermission(ctx, RequestPermissionParams{
			SessionID: sess.id,
			ToolCall: ToolCallUpdate{
				ToolCallID: s.nextToolCallID(),
				Title:      header,
				Kind:       "other",
				Status:     ToolCallPending,
				Content: []ToolCallContent{{
					Type:    "content",
					Content: &ContentBlock{Type: "text", Text: question.Question},
				}},
			},
			Options: options,
		}, &result)
		if err != nil {
			return nil, err
		}
		if result.Outcome.OptionID == "" || result.Outcome.OptionID == PermissionRejectOnce || result.Outcome.OptionID == PermissionRejectAlways {
			return nil, fmt.Errorf("user cancelled AskUser")
		}
		answers[header] = result.Outcome.OptionID
	}
	return answers, nil
}

func (s *Server) emitUpdate(sessionID string, update SessionUpdate) {
	if s.conn == nil || sessionID == "" {
		return
	}
	if s.isV2() {
		s.emitV2Update(sessionID, update)
		return
	}
	if err := s.conn.Notify(MethodSessionUpdate, SessionUpdateParams{
		SessionID: sessionID,
		Update:    update,
	}); err != nil {
		log.Printf("acp session update failed: %v", err)
	}
}

func (s *Server) getSession(id string) *acpSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

func (s *Server) removeSession(id string) {
	if s.isV2() {
		s.discardV2Streams(id)
	}
	s.mu.Lock()
	delete(s.sessions, id)
	s.mu.Unlock()
}

func (s *Server) requireInitialized() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.initialized {
		return fmt.Errorf("initialize must be called first")
	}
	return nil
}

func (s *Server) nextSessionID() string {
	n := s.sessionSeq.Add(1)
	// ACP clients often restart the agent process for each editor window. Include
	// a timestamp so a new session can never collide with persisted history from
	// an earlier ACP process.
	return fmt.Sprintf("acp-%d-%d", time.Now().UTC().UnixNano(), n)
}

func (s *Server) nextToolCallID() string {
	n := s.toolCallSeq.Add(1)
	return fmt.Sprintf("tool-%d", n)
}

func (sess *acpSession) beginPrompt(ctx context.Context, cancel context.CancelFunc) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.prompting || sess.closing {
		return false
	}
	sess.stopPromptCacheTimerLocked()
	sess.prompting = true
	sess.promptDone = make(chan struct{})
	sess.promptCtx = ctx
	sess.cancel = cancel
	return true
}

func (sess *acpSession) endPrompt() {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.endPromptLocked()
}

func (sess *acpSession) endPromptLocked() {
	sess.prompting = false
	sess.schedulePromptReleaseLocked()
	if sess.promptDone != nil {
		defer close(sess.promptDone)
		sess.promptDone = nil
	}
	// App.Config/client are read throughout the prompt; reconcile ancillary
	// state only once the prompt has returned. Main API calls already use the
	// confirmed live engine configuration.
	if sess.pendingConfig {
		if err := sess.application.SwitchModel(sess.cfg); err != nil {
			log.Printf("acp reconcile session config: %v", err)
		} else {
			sess.pendingConfig = false
		}
	}
	sess.promptCtx = nil
	if sess.cancel != nil {
		sess.cancel()
		sess.cancel = nil
	}
}

func (sess *acpSession) cancelPrompt() {
	sess.mu.Lock()
	cancel := sess.cancel
	sess.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (sess *acpSession) close() {
	sess.closeOnce.Do(func() {
		sess.mu.Lock()
		sess.closing = true
		sess.stopPromptCacheTimerLocked()
		stop, detach := sess.triggerStop, sess.triggerDetach
		sess.mu.Unlock()
		if stop != nil {
			close(stop)
		}
		if detach != nil {
			defer detach()
		}
		sess.cancelPrompt()
		if sess.application != nil {
			_ = sess.application.Close()
		}
	})
}

func conversationContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, timeout)
}

func applyWorkDir(cfg *config.Config, workDir string) {
	if cfg == nil || workDir == "" {
		return
	}
	previous := cfg.WorkDir
	cfg.WorkDir = workDir
	if cfg.Session.Dir == "" || cfg.Session.Dir == config.DefaultSessionDir(previous) {
		cfg.Session.Dir = config.DefaultSessionDir(cfg.WorkDir)
	}
	if cfg.Memory.Path == "" || cfg.Memory.Path == config.DefaultMemoryPath(previous) {
		cfg.Memory.Path = config.DefaultMemoryPath(cfg.WorkDir)
	}
}

func stopReason(ctx context.Context, result agent.AgentResult, err error) string {
	if errors.Is(ctx.Err(), context.Canceled) || (err != nil && errors.Is(err, context.Canceled)) || result.Error == context.Canceled.Error() {
		return StopReasonCancelled
	}
	if err != nil {
		return StopReasonRefusal
	}
	if result.Error != "" {
		if strings.Contains(result.Error, "max turns reached") {
			return StopReasonMaxTurn
		}
		if result.Error == context.Canceled.Error() {
			return StopReasonCancelled
		}
		return StopReasonRefusal
	}
	return StopReasonEndTurn
}

func decodeParams(raw json.RawMessage, dest any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dest)
}
