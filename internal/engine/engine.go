package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/solosw/solcode/internal/contextcompression"
	"sort"
	"strings"
	"sync"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/attach"
	"github.com/solosw/solcode/internal/hook"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/projectindex"
	"github.com/solosw/solcode/internal/skill"
	"github.com/solosw/solcode/internal/tool"
	"github.com/solosw/solcode/internal/trigger"
)

type Model interface {
	Send(ctx context.Context, req ModelRequest) (ModelResponse, error)
}

type ModelRequest struct {
	Prompt  string
	WorkDir string
}

type ModelResponse struct {
	Text string
}

type Usage struct {
	EstimatedContextTokens   int64
	InputTokens              int64
	OutputTokens             int64
	CacheCreationInputTokens int64
	CacheReadInputTokens     int64
	MaxContextTokens         int64
}

// MessageClient is the subset of anthropic.Client used by the engine loop.
type MessageClient interface {
	Create(ctx context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error)
}

type Config struct {
	// ModelKey identifies a provider/model for safe reasoning-history replay.
	ModelKey string
	// SubagentSessionDir enables independent child observation archives.
	SubagentSessionDir string
	Model              Model
	Client             MessageClient
	Hooks              *hook.Runtime
	Tools              *tool.Registry
	Permissions        *permission.Service
	ModelName          string
	SubagentModelName  string
	ModelContextLimit  func(model string) int64
	FastModelName      string
	ContextNudge       contextcompression.NudgeConfig
	MaxContextTokens   int64
	MaxTokens          int64
	SystemPrompt       string

	SystemPromptOverride string
	SystemPromptAppend   string

	// DisableToolSearch exposes the full model-visible catalog without routing.
	DisableToolSearch bool

	// ProjectRules are project-only instructions loaded from
	// <workDir>/.solcode (rules.md and rules/*.md) at startup.
	ProjectRules     string
	Skills           []SkillInfo
	SkillNames       []string          // legacy; used only when Skills is empty
	SkillRoots       []string          // absolute skill package roots for fallback path resolution
	SkillRootsByName map[string]string // activated skill name -> absolute package root
	// SkillRegistry resolves a skill name to its Definition, so a
	// router-selected skill can be force-loaded without a Skill tool round trip.
	SkillRegistry   *skill.Registry
	MaxTurns        int
	Stream          bool
	Thinking        bool
	ThinkingText    bool
	Effort          string
	TodoPath        string
	TextFileSystem  tool.TextFileSystem
	TerminalRunner  tool.TerminalRunner
	OnTextDelta     func(string)
	OnThinkingDelta func(string)
	OnToolStart     func(name string, input json.RawMessage, toolUseID string)
	OnToolDone      func(name string, output string, isError bool, toolUseID string)
	OnStatus        func(string)
	OnAgentProgress func(tool.AgentProgressEvent)
	OnUsage         func(Usage)
	OnAskUser       func(ctx context.Context, params tool.AskUserParams) (map[string]string, error)
	// AskUserAutoSelect answers AskUser without a human (Jev or first-option
	// fallback). Used for nested agents and AskUser timeouts.
	AskUserAutoSelect func(ctx context.Context, params tool.AskUserParams) (map[string]string, error)
	// OnTodosUpdated records a session-memory todolist snapshot after each
	// successful TodoWrite. Nil keeps TodoWrite persistence-only.
	OnTodosUpdated func(ctx context.Context, sessionID, workDir string, todos []tool.TodoItem)
	QueuedPrompts  func() []string
	// ParentToolExecutor delegates worker tools before local execution side effects.
	ParentToolExecutor   func(context.Context, ToolCall, *tool.UseContext) ToolResult
	PendingAgentMessages func(context.Context, agent.AgentConfig) ([]agent.Message, error)
	AckAgentMessages     func(context.Context, agent.AgentConfig, []string) error
	// AgentEventSource supplies push-driven parent events to native workers.
	AgentEventSource tool.AgentEventSource
	// Background scheduling applies only to main-agent Bash/Task calls.
	BackgroundTasksEnabled bool
	BackgroundYieldAfter   time.Duration
	RecordFileChange       func(ctx context.Context, uctx *tool.UseContext, change tool.FileChange)
	// CaptureCheckpoint records turn-start file content for code-only rewind.
	CaptureCheckpoint         func(path string, content *string)
	CaptureBaselineCheckpoint func(path string, existed bool) error
	// BindCheckpoint binds all callbacks and the fingerprint to one store/turn.
	BindCheckpoint func(context.Context, *tool.UseContext)
	// UncaptureCheckpoint removes a path from the active turn when a later
	// fingerprint net-diff against the turn baseline shows no remaining change.
	UncaptureCheckpoint func(path string)
	// ListCheckpointPaths returns relative paths captured for the active turn.
	ListCheckpointPaths func() []string
	// FingerprintBaseline returns the active turn's workdir fingerprint, or nil
	// when no turn baseline is available (falls back to per-invoke snapshots).
	FingerprintBaseline func() map[string]tool.FileFingerprint
	// CompactMessages is invoked mid-run when estimated context reaches MaxContextTokens (100%).
	// It must return a shorter message list. Nil disables mid-run compaction.
	CompactMessages func(ctx context.Context, messages []sdk.MessageParam) ([]sdk.MessageParam, error)
	// CompactionTriggerPercent forces the current model to call compress.
	CompactionTriggerPercent int
	// Router optionally adds a semantic fallback to lexical tool selection.
	// Nil keeps selection purely lexical.
	Router *Router
	// ShouldInjectWorkingSet lets an optional Jev decider choose whether the
	// changed task summary is useful enough to inject. Only meaningful task
	// switches consult it; compaction recovery and efficiency hints are local.
	// Nil uses the local event-driven policy.
	ShouldInjectWorkingSet func(ctx context.Context, state map[string]any) bool
	// Guardrail optionally holds a tool call for escalation before it runs.
	// It is advisory: permissions remain the control that grants access.
	Guardrail ToolGuardrail
}

type Engine struct {
	configMu       sync.RWMutex
	resetReasoning bool
	// Revoked opaque blocks stay revoked across main-agent retries that restart
	// from the original transcript, not just the first call after a switch.
	staleReasoning map[[32]byte]struct{}
	// runOwner shares prefix state. Each run owns a private config snapshot;
	// only the main run refreshes model fields at API-call boundaries.
	runOwner *Engine
	config   Config

	// stickyExtras is the session-scoped, only-growing set of non-core tool
	// names that have been sticky-enabled (ToolSearch hit, actual use, router).
	// Main and sub/task agents share it so the tools suffix stays aligned and
	// the public core prefix is never rebuilt from a different extras set.
	// Protected by stickyMu.
	stickyMu     sync.Mutex
	stickyExtras map[string]bool
}

func NewEngine(config Config) *Engine {
	return &Engine{config: config, stickyExtras: map[string]bool{}}
}

func (e *Engine) UpdateConfig(config Config) {
	e.configMu.Lock()
	defer e.configMu.Unlock()
	if e.config.ModelKey != config.ModelKey || e.config.ModelName != config.ModelName {
		e.resetReasoning = true
	}
	e.config = config
}

func (e *Engine) forRun() *Engine {
	if e.runOwner != nil {
		return e
	}
	e.configMu.RLock()
	defer e.configMu.RUnlock()
	return &Engine{config: e.config, runOwner: e}
}

// snapshotStickyExtras returns a copy of the shared sticky set for a run.
func (e *Engine) snapshotStickyExtras() map[string]bool {
	if e.runOwner != nil {
		return e.runOwner.snapshotStickyExtras()
	}
	e.stickyMu.Lock()
	defer e.stickyMu.Unlock()
	out := make(map[string]bool, len(e.stickyExtras))
	for name := range e.stickyExtras {
		out[name] = true
	}
	return out
}

// mergeStickyExtras records newly enabled non-core tools into the shared set.
// Only grows; names are never removed mid-session (prompt-cache stability).
func (e *Engine) mergeStickyExtras(enabled map[string]bool) {
	if e == nil || len(enabled) == 0 {
		return
	}
	if e.runOwner != nil {
		e.runOwner.mergeStickyExtras(enabled)
		return
	}
	e.stickyMu.Lock()
	defer e.stickyMu.Unlock()
	if e.stickyExtras == nil {
		e.stickyExtras = map[string]bool{}
	}
	for name, on := range enabled {
		if !on {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "" || coreToolNames[name] || hiddenFromModel[name] {
			continue
		}
		e.stickyExtras[name] = true
	}
}

func skillNameFromInput(input json.RawMessage) string {
	var params struct {
		Skill string `json:"skill"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(params.Skill))
}

func orderedSkillRoots(active string, roots []string) []string {
	active = strings.TrimSpace(active)
	out := make([]string, 0, len(roots))
	if active != "" {
		out = append(out, active)
	}
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" || root == active {
			continue
		}
		out = append(out, root)
	}
	return out
}

type RunRequest struct {
	// HostTerminal defers global lifecycle hooks until the host finishes retries.
	HostTerminal    bool
	Compression     *contextcompression.State
	WorkingSet      json.RawMessage
	Checkpoint      func(agent.Checkpoint) error
	CompactMessages func(context.Context, []sdk.MessageParam) ([]sdk.MessageParam, error)
	SkipPrompt      bool
	// CompactOnly runs compress without continuing the task.
	CompactOnly    bool
	AgentConfig    agent.AgentConfig
	SessionID      string
	Messages       []sdk.MessageParam
	SessionSummary string
	MemoryContext  []ContextItem
	// ProjectMemory is a stable system-prompt snapshot for this run.
	ProjectMemory string
	// RefreshMemory returns candidate indexes at model-call boundaries.
	// The supplied conversation snapshot is read-only.
	RefreshMemory    func(context.Context, []sdk.MessageParam) ([]ContextItem, error)
	ProjectKnowledge string
}

// PrefixSnapshot describes the stable tools+system public prefix shared by
// main and sub/task agents in one Engine. ExtraToolNames is the only-growing
// sticky set; Core is implicit (coreToolNames ∩ registry).
type PrefixSnapshot struct {
	ExtraToolNames []string
}

type RunResult struct {
	Compression *contextcompression.State
	AgentResult agent.AgentResult
	Messages    []sdk.MessageParam
}

func (e *Engine) Run(ctx context.Context, cfg agent.AgentConfig) agent.AgentResult {
	return e.RunWithHistory(ctx, RunRequest{AgentConfig: cfg}).AgentResult
}

func (e *Engine) RunWithHistory(ctx context.Context, req RunRequest) (result RunResult) {
	if req.AgentConfig.Role == "" || req.AgentConfig.Role == agent.AgentRoleMain {
		if group, ok := agent.SwarmFromContext(ctx); ok {
			req.AgentConfig.ProjectDir = group.ProjectDir
			req.AgentConfig.SwarmID = group.ID
			req.AgentConfig.WorkspaceMode = group.WorkspaceMode
		}
	}
	e = e.forRun()
	life := newLifecycle(ctx, e.config.Hooks, req)
	defer func() { life.finish(result, req.HostTerminal || req.CompactOnly) }()
	if e.config.Client == nil && e.config.Model != nil {
		result = e.runLegacyModel(ctx, req, life)
		life.delta(false, result.AgentResult.Output)
		return result
	}
	return e.runMessagesLoop(ctx, req, life)
}

func (e *Engine) runLegacyModel(ctx context.Context, req RunRequest, life *lifecycle) RunResult {
	cfg := req.AgentConfig
	messages := append([]sdk.MessageParam(nil), req.Messages...)
	userMsg, modelText, blocked, errText := e.promptInput(ctx, cfg)
	if !req.SkipPrompt {
		messages = append(messages, userMsg)
	}
	if err := req.saveCheckpoint("prompt", messages, nil, agent.TokenUsage{}, false); err != nil {
		return RunResult{AgentResult: agent.AgentResult{Error: err.Error(), NoRetry: true}, Messages: messages}
	}
	if blocked || errText != "" {
		return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: errText, NoRetry: true}, Messages: messages}
	}
	if len(req.Messages) > 0 {
		modelText = legacyHistoryPrompt(messages)
	}
	if cfg.RoleInstructions != "" {
		modelText = cfg.RoleInstructions + "\n\n" + modelText
	}
	life.emit(hook.Event{Name: hook.EventBeforeModelCall})
	response, err := e.config.Model.Send(ctx, ModelRequest{
		Prompt:  modelText,
		WorkDir: cfg.WorkDir,
	})
	if err != nil {
		return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: err.Error()}, Messages: messages}
	}
	if response.Text != "" {
		messages = append(messages, sdk.NewAssistantMessage(sdk.NewTextBlock(response.Text)))
	}
	return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Output: response.Text}, Messages: messages}
}

func (e *Engine) runMessagesLoop(ctx context.Context, runReq RunRequest, life *lifecycle) (result RunResult) {
	cfg := runReq.AgentConfig
	if e.config.Client == nil {
		return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: "engine has no anthropic client"}}
	}

	messages := append([]sdk.MessageParam(nil), runReq.Messages...)
	compression := runReq.Compression.Clone()
	runReq.Compression = compression
	contextEnabled := e.config.Tools != nil && e.config.Tools.Find(tool.CompressToolName) != nil
	contextWindowChanged := false
	defer func() {
		if contextEnabled || contextWindowChanged {
			_ = compression.Sync(result.Messages)
			result.Compression = compression
		}
	}()
	userMsg, modelText, blocked, errText := e.promptInput(ctx, cfg)
	prompt := modelText
	if !runReq.SkipPrompt {
		messages = append(messages, userMsg)
	}
	if blocked || errText != "" {
		return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: errText, NoRetry: true}, Messages: messages}
	}
	// Discover candidate repository files locally, without spending an LLM turn.
	// Paths are advisory: code contents still have to be read with BatchTool.
	if cfg.Role == "" || cfg.Role == agent.AgentRoleMain {
		if index := projectindex.Context(ctx, cfg.WorkDir, modelText); index != "" {
			if runReq.ProjectKnowledge != "" {
				runReq.ProjectKnowledge += "\n\n"
			}
			runReq.ProjectKnowledge += index
		}
	}

	turnLimit := cfg.MaxTurns
	if turnLimit <= 0 && !cfg.UnlimitedTurns {
		turnLimit = e.config.MaxTurns
	}
	if turnLimit <= 0 && !cfg.UnlimitedTurns {
		turnLimit = 10000
	}

	allTools := e.selectedTools(nil) // full registry pool; AllowedTools is executor-only
	// Start from the Engine-shared sticky set so subagents inherit extras main
	// (or earlier tasks) already paid to cache.
	enabledTools := e.snapshotStickyExtras()
	if enabledTools == nil {
		enabledTools = map[string]bool{}
	}
	// routingAttempted keeps the semantic router to one advisory request per
	// run instead of one per turn.
	routingAttempted := false
	// skillRouteResolved caches the skill routing answer until a queued user
	// request changes the task. An empty result is itself a resolved answer.
	skillRouteResolved := false
	var skillRoute []SkillInfo
	// skillRouteText is the rendered instructions of the selected skill, loaded
	// into the conversation so the selection cannot be ignored.
	var skillRouteText string
	executor := NewToolExecutorWithPermissions(e.config.Tools, e.config.Hooks, e.config.Permissions).
		WithGuardrail(e.config.Guardrail).
		WithAllowedTools(cfg.AllowedTools).
		withParentExecutor(e.config.ParentToolExecutor)
	executor.readOnly = cfg.ReadOnlyRole()
	builder := ContextBuilder{
		SystemPrompt:         e.config.SystemPrompt,
		SystemPromptOverride: e.config.SystemPromptOverride,
		SystemPromptAppend:   e.config.SystemPromptAppend,
		DisableToolSearch:    e.config.DisableToolSearch,
		AgentInstructions:    cfg.RoleInstructions,
		ProjectRules:         e.config.ProjectRules,
		ProjectMemory:        runReq.ProjectMemory,
		Skills:               e.config.Skills,
		SkillNames:           e.config.SkillNames,
	}
	// Task working set (§5): tracks files read/modified and confirmed facts so
	// later turns reuse local knowledge instead of re-exploring. Updated only
	// from tool results; never a model request.
	workingSet := RestoreWorkingSet(runReq.WorkingSet)
	workingSet.SetGoal(prompt)
	var runUsage agent.TokenUsage
	var issuedTool bool
	compressionFailures := 0
	contextWindowRetries := 0
	defer func() {
		if result.AgentResult.Error != "" && issuedTool {
			result.AgentResult.NoRetry = true
		}
	}()
	if cfg.RecoveryNote != "" {
		messages = append(messages, sdk.NewUserMessage(sdk.NewTextBlock(cfg.RecoveryNote)))
	}
	if err := runReq.saveCheckpoint("prompt", messages, workingSet, runUsage, false); err != nil {
		return RunResult{AgentResult: agent.AgentResult{Error: err.Error(), NoRetry: true}, Messages: messages}
	}
	// Efficiency controller (§7): local anti-loop signals. Advisory only; it
	// never issues requests, executes operations, or ends the run.
	efficiency := NewRequestEfficiencyController()
	// Ordinary tool results already carry fresh state: do not repeat the working
	// set after every read/edit. Summarize at task switches, recovery boundaries,
	// or when a local anti-loop signal needs it. A goal alone is not useful context.
	workingSetTaskChanged := true
	dynamic := newDynamicContext(runReq.Messages)
	var advisory efficiencyInjection
	currentTask := prompt

	var finalText string
	// The most recently activated skill owns relative resource paths for the
	// following tool calls. This avoids ambiguity when multiple user-level
	// skills all contain references/ or scripts/.
	activeSkillRoot := ""
	isMain := cfg.Role == "" || cfg.Role == agent.AgentRoleMain
	isTask := cfg.Role == agent.AgentRoleTask
	var botSwarmID string
	background := newBackgroundTools(isMain && e.config.BackgroundTasksEnabled, e.config.BackgroundYieldAfter)
	var agentEvents tool.AgentEventSource
	parentScope := &tool.UseContext{SessionID: nonEmpty(runReq.SessionID, string(cfg.ID)), AgentID: string(cfg.ID), WorkDir: cfg.ProjectWorkDir(), ProjectDir: cfg.ProjectWorkDir(), SwarmID: cfg.SwarmID, WorkspaceMode: cfg.WorkspaceMode}
	if e.config.AgentEventSource != nil {
		agentEvents = e.config.AgentEventSource
	} else if isMain && e.config.Tools != nil {
		agentEvents, _ = e.config.Tools.Find(tool.TaskToolName).(tool.AgentEventSource)
	}
	if agentEvents != nil {
		if background == nil {
			background = newBackgroundTools(true, 0)
			background.cooperativeOnly = true
		}
		background.parentEvents = func() (<-chan struct{}, bool) {
			wake, _, questions := agentEvents.ParentEvents(parentScope)
			return wake, questions
		}
	}
	backgroundDone := func(name, output string, isError bool, toolUseID string) {
		life.toolDone(name, output, isError, toolUseID)
		if e.config.OnToolDone != nil {
			e.config.OnToolDone(name, output, isError, toolUseID)
		}
	}
	defer func() {
		for _, notification := range background.abort(backgroundDone) {
			result.Messages = append(result.Messages, sdk.NewUserMessage(sdk.NewTextBlock(notification)))
		}
	}()
	drainBackground := func(skipSuccessfulBash bool) int {
		completed := 0
		notifications := background.drain(func(name, output string, isError bool, toolUseID string) {
			if !skipSuccessfulBash || name != tool.BashToolName || isError {
				completed++
			}
			backgroundDone(name, output, isError, toolUseID)
		})
		if e.config.AgentEventSource != nil {
			agentNotifications := e.config.AgentEventSource.DrainAgentNotifications(parentScope)
			completed += len(agentNotifications)
			notifications = append(notifications, agentNotifications...)
		} else if isMain && e.config.Tools != nil {
			if source, ok := e.config.Tools.Find(tool.TaskToolName).(tool.AgentNotificationSource); ok {
				agentNotifications := source.DrainAgentNotifications(parentScope)
				completed += len(agentNotifications)
				notifications = append(notifications, agentNotifications...)
			}
		}
		for _, notification := range notifications {
			// Completion is a new user-context notification, never a second
			// tool_result for an already acknowledged tool_use ID.
			messages = append(messages, sdk.NewUserMessage(sdk.NewTextBlock(notification)))
		}
		return completed
	}
	drainQueuedPrompts := func() int {
		if !isMain || e.config.QueuedPrompts == nil {
			return 0
		}
		count := 0
		for _, queued := range e.config.QueuedPrompts() {
			queued = permission.StripPlanModePrompt(strings.TrimSpace(queued))
			if queued == "" {
				continue
			}
			msg, _ := userMessageFromPrompt(queued, cfg.WorkDir)
			messages = append(messages, msg)
			currentTask = queued
			workingSet.SetGoal(queued)
			count++
		}
		if count > 0 {
			workingSetTaskChanged = true
			skillRouteResolved = false
			// New tasks may legitimately re-read files or repeat earlier searches.
			efficiency = NewRequestEfficiencyController()
			advisory = efficiencyInjection{}
		}
		return count
	}
	messageConfig := cfg
	if isMain {
		messageConfig.ParentSessionID = nonEmpty(runReq.SessionID, string(cfg.ID))
	}
	drainAgentMessages := func() (int, error) {
		return e.receiveAgentMessages(ctx, messageConfig, &runReq, &messages, workingSet, runUsage)
	}
	seenQuestions := map[string]bool{}
	drainQuestions := func() int {
		count := 0
		for _, notification := range agentEvents.PendingParentQuestions(ctx, parentScope) {
			if notification == "" || seenQuestions[notification] {
				continue
			}
			seenQuestions[notification] = true
			messages = append(messages, sdk.NewUserMessage(sdk.NewTextBlock(notification)))
			count++
		}
		return count
	}
	// Subscribe before draining: completion/questions cannot be lost between
	// an empty mailbox check and sleeping. Model calls remain on this loop.
	waitForAgentEvent := func() (int, error) {
		var queuedPromptTick <-chan time.Time
		if isMain && e.config.QueuedPrompts != nil {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			queuedPromptTick = ticker.C
		}
		for {
			var wake <-chan struct{}
			live, questions := false, false
			if agentEvents != nil {
				wake, live, questions = agentEvents.ParentEvents(parentScope)
			}
			messageCount, err := drainAgentMessages()
			if err != nil {
				return 0, err
			}
			injected := drainBackground(false) + drainQueuedPrompts() + messageCount
			if injected == 0 && questions {
				injected = drainQuestions()
			}
			if injected > 0 || questions || (!live && !background.hasPending()) {
				return injected, nil
			}
			var backgroundWake <-chan struct{}
			if background != nil {
				backgroundWake = background.wake
			}
		waiting:
			for {
				select {
				case <-ctx.Done():
					return 0, ctx.Err()
				case <-wake:
					break waiting
				case <-backgroundWake:
					break waiting
				case <-queuedPromptTick:
					if injected := drainQueuedPrompts(); injected > 0 {
						return injected, nil
					}
				}
			}
		}
	}
	emitProgress := func(kind, toolUseID, toolName, toolInput, output string, isError bool) {
		if !isTask || e.config.OnAgentProgress == nil {
			return
		}
		e.config.OnAgentProgress(tool.AgentProgressEvent{
			Kind:            kind,
			RunID:           cfg.RunID,
			ToolUseID:       toolUseID,
			AgentID:         string(cfg.ID),
			ParentAgentID:   string(cfg.ParentID),
			ParentToolUseID: cfg.ParentToolUseID,
			TaskID:          cfg.TaskID,
			Description:     cfg.Description,
			ToolName:        toolName,
			ToolInput:       toolInput,
			Output:          output,
			IsError:         isError,
		})
	}
	// Only a successful foreground turn can park the parent. A failure,
	// background receipt or event already consumed must reach the model.
	parkAfterTools := false
	for turn := 0; turnLimit <= 0 || turn < turnLimit; turn++ {
		if err := ctx.Err(); err != nil {
			return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: err.Error()}, Messages: messages}
		}
		messageCount, messageErr := drainAgentMessages()
		if messageErr != nil {
			return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: messageErr.Error(), NoRetry: true}, Messages: messages}
		}
		injected := drainBackground(false) + drainQueuedPrompts() + messageCount
		if parkAfterTools && injected == 0 && agentEvents != nil {
			_, live, questions := agentEvents.ParentEvents(parentScope)
			if live {
				// Re-drain even if a question arrived after the first drain.
				if !questions && e.config.OnStatus != nil {
					e.config.OnStatus("Waiting for child question or completion")
				}
				if _, err := waitForAgentEvent(); err != nil {
					return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: err.Error()}, Messages: messages}
				}
			}
		}
		parkAfterTools = false
		if isMain && cfg.Model == "" {
			messages = e.refreshMainModel(messages)
		}
		modelName := cfg.Model
		if modelName == "" {
			modelName = e.config.ModelName
		}
		// With search enabled send core + sticky + live matches; otherwise send
		// the full model-visible catalog. The executor always has the registry.
		//
		// AllowedTools is executor-only. Bot also narrows the model's catalog
		// by role before search, sticky tools or routing can select anything.
		// Only expose BatchTool for routine coding operations. Atomic tools
		// remain registered so batch children still pass the real executor.
		mode := e.config.Permissions.Mode()
		botMain := isMain && mode == permission.ModeBot
		if botMain && botSwarmID == "" {
			botSwarmID = agent.NewID("swarm")
		}
		visibleTools := make([]tool.Tool, 0, len(allTools))
		for _, candidate := range allTools {
			if mode == permission.ModeBot && !permission.BotToolVisible(candidate.Name(), !isMain) {
				continue
			}
			if tool.BatchWrapped(candidate.Name()) {
				continue
			}
			if candidate.Name() == tool.SubagentToolName {
				if !e.config.Permissions.DelegationEnabled() || !isMain {
					continue
				}
			}
			visibleTools = append(visibleTools, candidate)
		}
		tools := SelectToolsForTurn(visibleTools, nil, selectionQuery(prompt, ""), enabledTools, !e.config.DisableToolSearch)
		// When lexical matching resolved nothing beyond the core set, ask Jev
		// which capability the request is actually describing. This only runs on
		// the miss path, so prompts that name a tool keep their current behavior
		// and pay no extra request.
		//
		// It is attempted at most once per run: a miss that Jev also cannot
		// resolve would otherwise be re-asked on every turn of the loop.
		// Sub/task agents skip Jev tool routing so they do not grow a different
		// extras set from main on the same session prefix.
		if !e.config.DisableToolSearch && e.config.Router != nil && !routingAttempted && isMain {
			if misses := routerMisses(visibleTools, selectionQuery(prompt, ""), enabledTools, tools); len(misses) > 0 {
				routingAttempted = true
				for _, name := range e.config.Router.RouteTools(ctx, prompt, misses) {
					if hiddenFromModel[name] {
						continue
					}
					enabledTools[name] = true
				}
				// Jev declined or fell back: same discovery as ToolSearch —
				// sticky-enable only query hits this turn. A total miss means
				// nothing extra is enabled; FoldedTools keeps the model-driven
				// ToolSearch path without auto-opening MCP servers.
				if !hasNonCoreEnabled(enabledTools) {
					enableToolsFromQuery(visibleTools, prompt, enabledTools)
				}
				e.mergeStickyExtras(enabledTools)
				tools = SelectToolsForTurn(visibleTools, nil, selectionQuery(prompt, ""), enabledTools)
			}
		}
		// Mode policy is turn-local and must not rewrite the cached system
		// prefix. Plan mode (and future mode overlays) are materialized as
		// changed context messages via ModeInstructions.
		builder.ModeInstructions = ""
		if mode == permission.ModePlan {
			builder.ModeInstructions = planModeSystemPrompt()
			builder.PlanMode = true
		} else {
			builder.PlanMode = false
			builder.ModeInstructions = fmt.Sprintf("Current permission mode: %s. Plan mode is inactive. Earlier mode instructions are superseded. Tool execution remains subject to runtime permissions.", mode)
			if botMain {
				builder.ModeInstructions += " You are the Bot coordinator. Delegate all work including reads, edits, integration and verification through Task. Use Task, ReplyChild and AskUser for coordination. Manage progress, context and memory with TodoWrite, acp_status, compress, decompress, search_context and WriteMemory when available. Choose swarm and workspace per task. Use a shared worker to integrate private results. Task operations need no permission confirmation. Resolve child questions with ReplyChild and ask the user via AskUser only for missing decisions. Wait for actual results before reporting completion."
			} else if mode == permission.ModeBot {
				builder.ModeInstructions += " You are a Bot child. Execute the assigned work directly. Use AskParent for questions. Task is for sending messages and reading your mailbox only. The main agent handles user interaction and delegation."
			}
		}
		// Skill routing: keep the FULL catalog in the stable system prompt so
		// main and sub/task agents share the same skills section (prompt-cache
		// prefix). The selected skill is force-loaded into the dynamic user
		// context via ForceSkill — narrowing builder.Skills would rewrite system
		// and bust the tools+system cache across agents/turns.
		if !skillRouteResolved {
			skillRoute = e.routedSkills(ctx, currentTask)
			skillRouteResolved = true
			skillRouteText = e.forceLoadedSkill(ctx, currentTask, skillRoute)
		}
		// Always advertise the full configured catalog on the wire.
		builder.Skills = e.config.Skills
		builder.SkillNames = e.config.SkillNames
		builder.ForceSkill = skillRouteText
		// Tell the model what exists beyond this turn's schema list. Without
		// this it cannot know a capability is merely unloaded rather than
		// absent, so it will not think to search for it.
		builder.FoldedTools = ""
		if !e.config.DisableToolSearch {
			builder.FoldedTools = foldedToolsSummary(visibleTools, tools)
		}
		workingSet.BeginTurn(turn)
		efficiency.BeginTurn(turn)
		builder.WorkingSet = ""
		builder.EfficiencyNote = advisory.next(turn, efficiency.Hint())
		if workingSetTaskChanged && workingSet.HasContext() {
			var jevDecision func(context.Context) bool
			if e.config.ShouldInjectWorkingSet != nil {
				jevDecision = func(decisionCtx context.Context) bool {
					return e.config.ShouldInjectWorkingSet(decisionCtx, map[string]any{
						"task":              currentTask,
						"session_summary":   runReq.SessionSummary,
						"project_knowledge": runReq.ProjectKnowledge,
						"working_set":       workingSet.InjectionText(),
						"efficiency_note":   builder.EfficiencyNote,
						"turn":              turn,
						"reason":            "task_changed",
					})
				}
			}
			if workingSetInjectionAllowed(ctx, true, true, jevDecision) {
				builder.WorkingSet = workingSet.InjectionText()
			}
		}
		if builder.EfficiencyNote != "" && workingSet.HasContext() {
			builder.WorkingSet = workingSet.InjectionText()
		}
		if runReq.RefreshMemory != nil {
			items, err := runReq.RefreshMemory(ctx, append([]sdk.MessageParam(nil), messages...))
			if err != nil {
				return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: fmt.Sprintf("refresh memory: %v", err), NoRetry: true}, Messages: messages}
			}
			runReq.MemoryContext = items
		}
		messages = dynamic.append(messages, builder, runReq, workingSetTaskChanged)
		workingSetTaskChanged = false
		// Only recall is request-local. Other overlays are already in history.
		requestBuilder := builder
		requestBuilder.ModeInstructions = ""
		requestBuilder.AgentInstructions = ""
		requestBuilder.ForceSkill = ""
		requestBuilder.FoldedTools = ""
		requestBuilder.WorkingSet = ""
		requestBuilder.EfficiencyNote = ""
		buildReq := BuildRequest{
			Model:         modelName,
			MemoryContext: runReq.MemoryContext,
			MaxTokens:     e.config.MaxTokens,
			WorkDir:       cfg.WorkDir,
			Messages:      messages,
			Tools:         tools,
			Thinking:      e.config.Thinking,
			ThinkingText:  e.config.ThinkingText,
			Effort:        e.config.Effort,
			Stream:        e.config.Stream,
		}
		windowTrimmed := false
		trimWindow := func(rejected bool) error {
			next, err := recentContextWindow(messages, requestBuilder, buildReq, e.config.MaxContextTokens, rejected)
			if err != nil {
				return err
			}
			staged := compression.Clone()
			if err := staged.Sync(messages); err != nil {
				return err
			}
			if err := staged.Sync(next); err != nil {
				return err
			}
			staged.Revision++
			staged.Nudge = contextcompression.NudgeState{}
			staged.Forced = contextcompression.ForcedState{}
			checkpointReq := runReq
			checkpointReq.Compression = staged
			if err := checkpointReq.saveCheckpoint("context_window", next, workingSet, runUsage, true); err != nil {
				return err
			}
			compression = staged
			runReq.Compression = staged
			messages, buildReq.Messages = next, next
			runReq.SessionSummary, runReq.ProjectKnowledge = "", ""
			if runReq.RefreshMemory == nil {
				runReq.MemoryContext, buildReq.MemoryContext = nil, nil
			}
			dynamic = newDynamicContext(next)
			efficiency = NewRequestEfficiencyController()
			efficiency.BeginTurn(turn)
			advisory = efficiencyInjection{}
			builder.EfficiencyNote = ""
			windowTrimmed = true
			contextWindowChanged = true
			compressionFailures = 0
			if e.config.OnStatus != nil {
				e.config.OnStatus("Context window trimmed; continuing with recent messages")
			}
			return nil
		}
		if e.config.MaxContextTokens > 0 && requestBuilder.EstimateContextTokens(buildReq) >= e.config.MaxContextTokens {
			if err := trimWindow(false); err != nil {
				return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: err.Error(), NoRetry: true}, Messages: messages}
			}
		}
		compressionBefore := buildReq
		compressionBefore.Messages = append([]sdk.MessageParam(nil), messages...)
		forceCompress := false
		if contextEnabled && isMain && !windowTrimmed {
			var compactErr error
			messages, forceCompress, compactErr = e.prepareForcedCompression(compression, messages, requestBuilder, buildReq, runReq.CompactOnly)
			if compactErr != nil {
				if err := trimWindow(false); err != nil {
					return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: err.Error(), NoRetry: true}, Messages: messages}
				}
				forceCompress = false
			}
			buildReq.Messages = messages
		}
		if runReq.CompactOnly && !forceCompress {
			return RunResult{Messages: messages}
		}
		if forceCompress && compressionFailures >= 3 {
			return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: "mandatory compress failed after 3 attempts; history is preserved; inspect compress tool errors", NoRetry: true}, Messages: messages}
		}
		if contextEnabled && !forceCompress && !windowTrimmed {
			var nudgeErr error
			messages, nudgeErr = e.appendContextNudge(compression, messages, requestBuilder, buildReq)
			if nudgeErr != nil {
				return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: nudgeErr.Error(), NoRetry: true}, Messages: messages}
			}
			buildReq.Messages = messages
		}
		if e.config.MaxContextTokens > 0 && requestBuilder.EstimateContextTokens(buildReq) >= e.config.MaxContextTokens {
			if err := trimWindow(false); err != nil {
				return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: err.Error(), NoRetry: true}, Messages: messages}
			}
			forceCompress = false
		}
		if err := runReq.saveCheckpoint("request", messages, workingSet, runUsage, false); err != nil {
			return RunResult{AgentResult: agent.AgentResult{Error: err.Error(), NoRetry: true}, Messages: messages}
		}
		// Routing/compaction may take time. Capture the confirmed model again
		// immediately before Create, not just at the start of this tool turn.
		if isMain && cfg.Model == "" {
			messages = e.refreshMainModel(messages)
			modelName = e.config.ModelName
			buildReq.Model, buildReq.Messages = modelName, messages
			buildReq.MaxTokens = e.config.MaxTokens
			buildReq.Thinking, buildReq.ThinkingText = e.config.Thinking, e.config.ThinkingText
			buildReq.Effort, buildReq.Stream = e.config.Effort, e.config.Stream
		}
		if e.config.MaxContextTokens > 0 && requestBuilder.EstimateContextTokens(buildReq) >= e.config.MaxContextTokens {
			if err := trimWindow(false); err != nil {
				return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: err.Error(), NoRetry: true}, Messages: messages}
			}
			forceCompress = false
		}
		life.emit(hook.Event{Name: hook.EventBeforeModelCall})
		req := requestBuilder.Build(buildReq)
		if forceCompress {
			req.ForceTool = tool.CompressToolName
			req.Thinking, req.ThinkingText, req.Effort = false, false, ""
			if e.config.OnStatus != nil {
				e.config.OnStatus("Compacting...")
			}
		}
		compressionRevision := compression.Revision
		textStreamed, thinkingStreamed := false, false
		if isMain && !forceCompress {
			req.OnTextDelta = e.config.OnTextDelta
			req.OnThinkingDelta = e.config.OnThinkingDelta
		} else if isTask && e.config.OnAgentProgress != nil {
			req.OnTextDelta = func(text string) {
				if text != "" {
					textStreamed = true
					emitProgress("text_delta", "", "", "", text, false)
				}
			}
			req.OnThinkingDelta = func(text string) {
				if text != "" {
					thinkingStreamed = true
					emitProgress("thinking_delta", "", "", "", text, false)
				}
			}
		}
		var message *sdk.Message
		var err error
		if forceCompress {
			message, err = e.createForcedCompression(ctx, req, requestBuilder.EstimateContextTokens(buildReq), forcedCompressionTimeout)
		} else {
			life.bind(&req)
			message, err = e.config.Client.Create(ctx, req)
			life.response(message)
		}
		if err != nil {
			if contextLimitError(err) && contextWindowRetries < 3 && ctx.Err() == nil {
				if trimErr := trimWindow(true); trimErr != nil {
					return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: fmt.Sprintf("%v; context window recovery failed: %v", err, trimErr), NoRetry: true}, Messages: messages}
				}
				contextWindowRetries++
				if runReq.CompactOnly {
					return RunResult{Messages: messages}
				}
				turn--
				continue
			}
			return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: err.Error(), NoRetry: forceCompress || contextLimitError(err)}, Messages: messages}
		}
		if forceCompress {
			if message == nil {
				return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: "mandatory compress returned no message; history is preserved", NoRetry: true}, Messages: messages}
			}
			if message.StopReason == sdk.StopReasonMaxTokens {
				return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: "mandatory compress output reached its token limit; history is preserved; retry compression with a shorter summary or smaller safe range", NoRetry: true}, Messages: messages}
			}
			uses := cpanthropic.ToolUseBlocks(message)
			if message.StopReason != sdk.StopReasonToolUse || len(uses) != 1 || uses[0].Name != tool.CompressToolName {
				return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: "model did not honor mandatory compress tool_choice; history is preserved", NoRetry: true}, Messages: messages}
			}
		}
		// Non-streaming providers still expose child messages, without replaying
		// blocks already delivered by streaming callbacks.
		if isTask {
			for _, block := range message.Content {
				switch block.Type {
				case "text":
					if !textStreamed {
						emitProgress("text_delta", "", "", "", block.Text, false)
					}
				case "thinking":
					if !thinkingStreamed {
						emitProgress("thinking_delta", "", "", "", block.Thinking, false)
					}
				}
			}
		}
		runUsage.Add(agent.TokenUsage{InputTokens: message.Usage.InputTokens, OutputTokens: message.Usage.OutputTokens, CacheCreationInputTokens: message.Usage.CacheCreationInputTokens, CacheReadInputTokens: message.Usage.CacheReadInputTokens})
		estimatedContextTokens := requestBuilder.EstimateContextTokens(buildReq)
		// Report billing usage for main and task/subagent turns. Only the main
		// agent supplies EstimatedContextTokens so occupancy stays tied to the
		// parent context window; task turns send 0 and must not clobber it.
		if e.config.OnUsage != nil {
			usage := Usage{
				InputTokens:              message.Usage.InputTokens,
				OutputTokens:             message.Usage.OutputTokens,
				CacheCreationInputTokens: message.Usage.CacheCreationInputTokens,
				CacheReadInputTokens:     message.Usage.CacheReadInputTokens,
				MaxContextTokens:         e.config.MaxContextTokens,
			}
			if isMain {
				usage.EstimatedContextTokens = estimatedContextTokens
			}
			e.config.OnUsage(usage)
		}
		finalText = cpanthropic.TextFromMessage(message)
		messages = append(messages, message.ToParam())
		if err := runReq.saveCheckpoint("response", messages, workingSet, runUsage, false); err != nil {
			return RunResult{AgentResult: agent.AgentResult{Error: err.Error(), NoRetry: true}, Messages: messages}
		}
		if message.StopReason == sdk.StopReasonRefusal {
			return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: "model refused request", NoRetry: true}, Messages: messages}
		}
		toolUses := cpanthropic.ToolUseBlocks(message)
		if len(toolUses) > 0 {
			issuedTool = true
		}
		if message.StopReason != sdk.StopReasonToolUse || len(toolUses) == 0 {
			// A successful Bash completion during a reply may stay in history.
			// Always deliver failures so the model can recover.
			mode := e.config.Permissions.Mode()
			skipSuccessfulBash := mode == permission.ModeBot || mode == permission.ModeBypass || mode == permission.ModeUltra
			messageCount := 0
			if turnLimit <= 0 || turn+1 < turnLimit {
				var messageErr error
				messageCount, messageErr = drainAgentMessages()
				if messageErr != nil {
					return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: messageErr.Error(), NoRetry: true}, Messages: messages}
				}
			}
			injected := drainBackground(skipSuccessfulBash) + drainQueuedPrompts() + messageCount
			if injected > 0 {
				if turnLimit > 0 && turn+1 >= turnLimit {
					return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: fmt.Sprintf("max turns reached: %d; queued/background messages saved but not processed", turnLimit)}, Messages: messages}
				}
				continue
			}
			live, questions := false, false
			if agentEvents != nil {
				_, live, questions = agentEvents.ParentEvents(parentScope)
			}
			if live || background.hasPending() {
				if turnLimit > 0 && turn+1 >= turnLimit {
					return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: fmt.Sprintf("max turns reached: %d; child work remains pending", turnLimit)}, Messages: messages}
				}
				if questions {
					if drainQuestions() > 0 {
						continue
					}
				} else {
					if e.config.OnStatus != nil {
						e.config.OnStatus("Waiting for child question or background completion")
					}
					if n, err := waitForAgentEvent(); err != nil {
						return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: err.Error()}, Messages: messages}
					} else if n > 0 {
						continue
					}
				}
			}
			e.runStopHook(ctx, cfg)
			return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Output: finalText}, Messages: messages}
		}

		parkAfterTools = !forceCompress
		results := make([]cpanthropic.ToolResult, 0, len(toolUses))
		for _, use := range toolUses {
			if err := ctx.Err(); err != nil {
				return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: err.Error()}, Messages: messages}
			}
			input := cpanthropic.RawInput(use.Input)
			if isMain && e.config.OnToolStart != nil {
				e.config.OnToolStart(use.Name, input, use.ID)
			}
			emitProgress("tool_start", use.ID, use.Name, string(input), "", false)
			callSkillRoots := orderedSkillRoots(activeSkillRoot, e.config.SkillRoots)
			currentMode := e.config.Permissions.Mode()
			toolEnv := ToolEnv{
				UseContext: &tool.UseContext{
					SessionID:         nonEmpty(runReq.SessionID, string(cfg.ID)),
					ParentContext:     e.forkSource(use.Name, messages, workingSet, compression),
					MessageID:         use.ID,
					RunID:             cfg.RunID,
					WorkDir:           cfg.WorkDir,
					ProjectDir:        cfg.ProjectWorkDir(),
					SwarmID:           cfg.SwarmID,
					BotSwarmID:        botSwarmID,
					WorkspaceMode:     cfg.WorkspaceMode,
					SkillRoots:        callSkillRoots,
					AgentID:           string(cfg.ID),
					AgentRole:         string(cfg.Role),
					AllowedTools:      cfg.AllowedTools,
					PermissionMode:    string(currentMode),
					TodoPath:          e.config.TodoPath,
					SubagentModel:     e.config.SubagentModelName,
					ModelContextLimit: e.modelContextResolver(),
					FastModel:         e.config.FastModelName,
					TextFileSystem:    e.config.TextFileSystem,
					TerminalRunner:    e.config.TerminalRunner,
					Status: func(status string) {
						if e.config.OnStatus != nil {
							e.config.OnStatus(status)
						}
					},
					OnAgentProgress: e.config.OnAgentProgress,
					RecordFileChange: func(changeCtx context.Context, change tool.FileChange) {
						if e.config.RecordFileChange != nil {
							e.config.RecordFileChange(changeCtx, &tool.UseContext{
								SessionID:  nonEmpty(runReq.SessionID, string(cfg.ID)),
								WorkDir:    cfg.WorkDir,
								SkillRoots: callSkillRoots,
							}, change)
						}
					},
					CaptureCheckpoint:         e.config.CaptureCheckpoint,
					CaptureBaselineCheckpoint: e.config.CaptureBaselineCheckpoint,
					UncaptureCheckpoint:       e.config.UncaptureCheckpoint,
					ListCheckpointPaths:       e.config.ListCheckpointPaths,
					FingerprintBaseline: func() map[string]tool.FileFingerprint {
						if e.config.FingerprintBaseline == nil {
							return nil
						}
						return e.config.FingerprintBaseline()
					}(),
					AskUser:           e.config.OnAskUser,
					AskUserAutoSelect: e.config.AskUserAutoSelect,
					OnTodosUpdated: func(todoCtx context.Context, todos []tool.TodoItem) {
						if e.config.OnTodosUpdated == nil {
							return
						}
						e.config.OnTodosUpdated(todoCtx, nonEmpty(runReq.SessionID, string(cfg.ID)), cfg.WorkDir, todos)
					},
				},
			}
			if e.config.BindCheckpoint != nil {
				e.config.BindCheckpoint(ctx, toolEnv.UseContext)
			}
			toolEnv.UseContext.BatchTools = e.config.Tools.All
			toolEnv.UseContext.ContextControl = func(controlCtx context.Context, name string, req contextcompression.Request) (any, error) {
				if err := controlCtx.Err(); err != nil {
					return nil, err
				}
				next := compression.Clone()
				if err := next.Sync(messages); err != nil {
					return nil, err
				}
				var data any
				var err error
				changed := false
				switch name {
				case tool.ACPStatusToolName:
					switch req.View {
					case "overview", "ranges":
						limit := req.Limit
						if limit <= 0 {
							limit = 20
						}
						data = next.Overview(int(e.config.MaxContextTokens), min(200, limit))
					case "", "messages":
						data = next.StatusPage(int(e.config.MaxContextTokens), req.Offset, req.Limit)
					default:
						return nil, fmt.Errorf("unknown status view %q; use overview, ranges or messages", req.View)
					}
				case tool.SearchContextToolName:
					data, err = next.Search(req.Query, req.Offset, req.Limit)
				case tool.DecompressToolName:
					if req.Restore {
						err = next.Restore(req.BlockID, req.Deep, int(e.config.MaxContextTokens)*3/4)
						changed = err == nil
						data = map[string]any{"restored": changed, "block_id": req.BlockID}
					} else {
						data, err = next.Read(req.BlockID, req.Deep, req.Offset, req.Limit)
					}
				case tool.CompressToolName:
					var ref string
					ref, err = next.Compress(req)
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
					if name == tool.DecompressToolName && e.config.MaxContextTokens > 0 {
						preview := buildReq
						preview.Messages = view
						if requestBuilder.EstimateContextTokens(preview) >= e.config.MaxContextTokens {
							return nil, fmt.Errorf("restored request exceeds context budget; read evidence with pagination")
						}
					}
					if name == tool.CompressToolName {
						before := requestBuilder.EstimateContextTokens(compressionBefore)
						receipt := data.(map[string]any)
						receipt["active_before_tokens"] = contextcompression.Tokens(compressionBefore.Messages)
						receipt["request_before_tokens"] = before
						receipt["estimates_include_tool_overhead"] = true
						receipt["estimate_scope"] = "post_tool_result_before_runtime_updates"
						preview := buildReq
						var after int64
						// Include the retained summary call and this receipt, not just the fold.
						for i := 0; i < 4; i++ {
							encoded, _ := json.Marshal(receipt)
							blocks := append(cpanthropic.ToolResultBlocks(results), sdk.NewToolResultBlock(use.ID, string(encoded), false))
							preview.Messages = append(append([]sdk.MessageParam(nil), view...), sdk.NewUserMessage(blocks...))
							after = requestBuilder.EstimateContextTokens(preview)
							activeAfter := contextcompression.Tokens(preview.Messages)
							receipt["active_after_tokens"] = activeAfter
							receipt["active_saved_tokens"] = receipt["active_before_tokens"].(int) - activeAfter
							receipt["request_after_tokens"] = after
							receipt["request_saved_tokens"] = before - after
						}
						if forceCompress {
							minimum := forcedCompressionMinSavings(before)
							if runReq.CompactOnly {
								minimum = 1
							}
							if before-after < minimum {
								overview := compression.Overview(int(e.config.MaxContextTokens), 0)
								recommended, _ := json.Marshal(overview.RecommendedRange)
								return nil, fmt.Errorf("mandatory compress insufficient net progress: request before=%d after=%d saved=%d; need at least %d tokens including summary call and receipt; select a larger older range or shorten the summary; recommended_range=%s; history is preserved", before, after, before-after, minimum, recommended)
							}
							next.Forced = contextcompression.ForcedState{Budget: int(e.config.MaxContextTokens), BaselineTokens: int(after)}
						}
						next.Nudge.Compressed(int(after))
					}
					staged := runReq
					staged.Compression = next
					if err := staged.saveCheckpoint("context_"+name, view, workingSet, runUsage, true); err != nil {
						return nil, err
					}
					messages = view
				}
				*compression = *next
				return data, nil
			}
			toolEnv.UseContext.BatchLookup = e.config.Tools.Find
			toolEnv.UseContext.BatchDispatch = func(batchCtx context.Context, name string, childInput json.RawMessage) (*tool.ContentBlock, error) {
				if name == tool.BatchToolName {
					return nil, fmt.Errorf("nested batches are not supported")
				}
				childEnv := toolEnv
				childEnv.OutputManaged = true
				child := executor.Execute(batchCtx, ToolCall{Name: name, Input: childInput}, childEnv)
				// Bash runs serially. PTC itself can succeed after a failed command.
				if name == tool.BashToolName && child.IsError {
					parkAfterTools = false
				}
				if child.Content == nil {
					return tool.ErrorResult("tool produced no result"), nil
				}
				return child.Content, nil
			}
			if use.Name == tool.BatchToolName && isMain && e.config.BackgroundTasksEnabled {
				// PTC serializes Bash calls. Short foreground commands keep the batch
				// card and its context. A detached terminal needs its own activity ID.
				toolEnv.UseContext.PTCBash = func(script context.Context, input json.RawMessage) (*tool.ContentBlock, bool) {
					var params tool.BashParams
					_ = json.Unmarshal(input, &params)
					timeout := params.Timeout
					if timeout <= 0 {
						timeout = tool.DefaultTimeout
					}
					deadline, _ := script.Deadline()
					commandLimit := time.Duration(min(timeout, tool.MaxTimeout)) * time.Millisecond
					if len(background.pending) >= maxBackgroundTools || (!params.RunInBackground && commandLimit < time.Until(deadline)) {
						content, _ := toolEnv.UseContext.BatchDispatch(script, tool.BashToolName, input)
						return content, false
					}
					child := *toolEnv.UseContext
					child.MessageID = agent.NewID("ptc-bash")
					if e.config.OnToolStart != nil {
						e.config.OnToolStart(tool.BashToolName, input, child.MessageID)
					}
					result := background.schedule(ctx, script, tool.BashToolName, child.MessageID, params.RunInBackground, func(runCtx context.Context, onStart func()) ToolResult {
						return executor.Execute(runCtx, ToolCall{Name: tool.BashToolName, Input: input}, ToolEnv{UseContext: &child, OnInvokeStart: onStart, OutputManaged: true})
					})
					if result.IsError || result.Background {
						parkAfterTools = false
					}
					if !result.Background && e.config.OnToolDone != nil {
						e.config.OnToolDone(tool.BashToolName, result.Content.Text, result.IsError, child.MessageID)
					}
					return result.Content, result.Background
				}
			}
			toolResult := background.execute(ctx, backgroundSchedulingName(e.config.Tools, use.Name), use.ID, input, func(runCtx context.Context, onStart func()) ToolResult {
				env := toolEnv
				env.OnInvokeStart = onStart
				return executor.Execute(runCtx, ToolCall{Name: use.Name, Input: input}, env)
			})
			// Update the local working set from this tool result (§5). No model
			// request is made; this only records paths/hashes and invalidates
			// stale cached content.
			observeWorkingSet(workingSet, use.Name, input, toolEnv.UseContext, toolResult)
			// Record local anti-loop signals (§7). No model request.
			efficiency.ObserveCall(use.Name, input, toolResult)
			if use.Name == tool.SkillToolName && !toolResult.IsError {
				if name := skillNameFromInput(input); name != "" {
					if root := e.config.SkillRootsByName[name]; root != "" {
						activeSkillRoot = root
					}
					// Bundled computer-use skill documents a non-core tool; sticky-
					// enable it so subsequent turns include the ComputerUse schema.
					if name == "computer-use" {
						enabledTools[tool.ComputerUseToolName] = true
					}
				}
			}
			// Keep tools the model actually used (and ToolSearch hits) sticky so
			// subsequent turns retain their schemas without re-sending the full
			// MCP inventory. Merge into the Engine-shared set so subagents see
			// the same extras suffix (public prefix stability).
			if !toolResult.IsError {
				enabledTools[use.Name] = true
				if use.Name == tool.ToolSearchToolName {
					enableToolsFromSearch(allTools, input, enabledTools)
				}
				e.mergeStickyExtras(enabledTools)
			}
			apiResult := toolResultToAPI(use.ID, toolResult)
			text := apiResult.Text
			isError := apiResult.IsError
			if isError || toolResult.Background {
				parkAfterTools = false
			}
			if !toolResult.Background {
				life.toolDone(use.Name, text, isError, use.ID)
			}
			if isMain && !toolResult.Background && e.config.OnToolDone != nil {
				// UI gets caption text only — never dump base64 image payloads.
				e.config.OnToolDone(use.Name, text, isError, use.ID)
			}
			emitProgress("tool_done", use.ID, use.Name, "", text, isError)
			// Tool failures/timeouts (and Task tool errors) must not abort the agent
			// loop — especially Task sub-agents, which should keep running and recover
			// from is_error tool_results. Only context cancel / model errors stop the run.
			results = append(results, apiResult)
			// Persist each result, including a partial multi-call exchange, before
			// executing the next call. Do not discard a result merely on cancellation.
			partial := append(append([]sdk.MessageParam(nil), messages...), sdk.NewUserMessage(cpanthropic.ToolResultBlocks(results)...))
			if err := runReq.saveCheckpoint("tool_result", partial, workingSet, runUsage, false); err != nil {
				return RunResult{AgentResult: agent.AgentResult{Error: err.Error(), NoRetry: true}, Messages: partial}
			}
			if err := ctx.Err(); err != nil {
				return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: err.Error(), NoRetry: true}, Messages: partial}
			}
		}
		messages = append(messages, sdk.NewUserMessage(cpanthropic.ToolResultBlocks(results)...))
		if forceCompress {
			if compression.Revision == compressionRevision {
				compressionFailures++
			} else {
				compressionFailures = 0
				if runReq.CompactOnly {
					return RunResult{Messages: messages}
				}
			}
			if e.config.OnStatus != nil {
				e.config.OnStatus("Thinking…")
			}
			// Maintenance preserves the original task's turn budget.
			turn--
		}
	}

	if background.hasPending() {
		return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: fmt.Sprintf("max turns reached: %d; unfinished background calls canceled", turnLimit)}, Messages: messages}
	}

	e.runStopHook(ctx, cfg)
	if finalText != "" {
		return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Output: finalText}, Messages: messages}
	}
	return RunResult{AgentResult: agent.AgentResult{AgentID: cfg.ID, Error: fmt.Sprintf("max turns reached: %d", turnLimit)}, Messages: messages}
}

func (e *Engine) promptInput(ctx context.Context, cfg agent.AgentConfig) (sdk.MessageParam, string, bool, string) {
	if event, ok := trigger.Current(ctx); ok && event.Source != "user" && (cfg.Role == "" || cfg.Role == agent.AgentRoleMain) {
		return sdk.NewUserMessage(sdk.NewTextBlock(cfg.Prompt)), cfg.Prompt, false, ""
	}
	prompt, blocked, errText := e.runUserPromptHook(ctx, cfg, cfg.Prompt)
	msg, text := userMessageFromPrompt(permission.StripPlanModePrompt(prompt), cfg.WorkDir)
	return msg, text, blocked, errText
}

// userMessageFromPrompt expands @path attachments (inlining text files and
// converting images to multimodal blocks) into a user MessageParam.
func userMessageFromPrompt(prompt, workDir string) (sdk.MessageParam, string) {
	expanded := attach.Expand(prompt, workDir)
	return attach.UserMessage(expanded), expanded.Text
}

// toolResultToAPI maps a tool ContentBlock into an API tool_result payload.
// Image results carry base64 data for multimodal tool_result content.
func toolResultToAPI(toolUseID string, toolResult ToolResult) cpanthropic.ToolResult {
	out := cpanthropic.ToolResult{
		ToolUseID: toolUseID,
		IsError:   true,
	}
	if toolResult.Content == nil {
		return out
	}
	out.Text = toolResult.Content.Text
	out.IsError = toolResult.IsError || toolResult.Content.IsError
	if toolResult.Content.Type == "image" && toolResult.Content.Data != "" {
		out.ImageMimeType = toolResult.Content.MimeType
		out.ImageData = toolResult.Content.Data
	}
	for _, image := range toolResult.Content.Images {
		if image.Type != "image" || image.Data == "" {
			continue
		}
		out.ImageBlocks = append(out.ImageBlocks, sdk.ToolResultBlockParamContentUnion{OfImage: &sdk.ImageBlockParam{Source: sdk.ImageBlockParamSourceUnion{OfBase64: &sdk.Base64ImageSourceParam{MediaType: sdk.Base64ImageSourceMediaType(image.MimeType), Data: image.Data}}}})
	}
	return out
}

func workingSetInjectionAllowed(ctx context.Context, taskChanged, meaningful bool, jevDecision func(context.Context) bool) bool {
	if !taskChanged || !meaningful {
		return false
	}
	if jevDecision != nil {
		return jevDecision(ctx)
	}
	return true
}

func nonEmpty(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

// selectedTools returns the registry pool available to this agent run.
//
// AllowedTools no longer shrinks this pool: the wire schema always starts from
// the shared core set (SelectToolsForTurn) and AllowedTools is enforced at
// execute time. The allowed argument is retained for call-site compatibility
// and ignored when building the pool.
func (e *Engine) selectedTools(_ []string) []tool.Tool {
	if e.config.Tools == nil {
		return nil
	}
	return e.config.Tools.All()
}

// effectiveToolAllowlist is retained for tests that still exercise the legacy
// SelectToolsForTurn allowlist path. The engine loop no longer uses it for
// schema selection — AllowedTools is executor-only.
func effectiveToolAllowlist(cfg agent.AgentConfig) []string {
	if len(cfg.AllowedTools) == 0 {
		return nil
	}
	return cfg.AllowedTools
}

// PrefixExtras returns the current shared sticky extra tool names (copy).
// Useful for tests and for parents that want to snapshot the public suffix.
func (e *Engine) PrefixExtras() []string {
	snap := e.snapshotStickyExtras()
	if len(snap) == 0 {
		return nil
	}
	names := make([]string, 0, len(snap))
	for name := range snap {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// PrefixSnapshot returns the shared only-growing extras suffix for this Engine.
// Main and sub/task agents read the same snapshot so tools[] stay cache-aligned.
func (e *Engine) PrefixSnapshot() PrefixSnapshot {
	if e == nil {
		return PrefixSnapshot{}
	}
	return PrefixSnapshot{ExtraToolNames: e.PrefixExtras()}
}

// routedSkills returns the skill catalog to advertise for this prompt.
//
// When Jev routing is configured it asks which single skill fits and returns
// only that one, which makes the model's choice unambiguous and keeps the
// prompt smaller. Anything else — Jev off, no skills, no confident match, or an
// explicit "none" — returns the full catalog unchanged, so the model still
// selects on its own.
func (e *Engine) routedSkills(ctx context.Context, prompt string) []SkillInfo {
	if e.config.Router == nil || len(e.config.Skills) == 0 {
		return e.config.Skills
	}
	chosen := e.config.Router.RouteSkills(ctx, prompt, e.config.Skills)
	if chosen == "" {
		return e.config.Skills
	}
	for _, info := range e.config.Skills {
		if strings.EqualFold(strings.TrimSpace(info.Name), chosen) {
			return []SkillInfo{info}
		}
	}
	return e.config.Skills
}

// forceLoadedSkill renders the skill Jev selected for this run, or "" when none
// was selected.
//
// Selecting a skill is a decision, and a decision the model can ignore is not
// worth a request: advertising the skill only narrows the catalog, leaving the
// model free to skip it. So the chosen skill's instructions are loaded into the
// conversation directly, the same text the Skill tool would have returned.
//
// Returns "" for the "none" downgrade, which is the explicit hand-back: no
// skill fits confidently, so the model decides for itself with the full catalog.
func (e *Engine) forceLoadedSkill(ctx context.Context, prompt string, skills []SkillInfo) string {
	if e.config.Router == nil || e.config.SkillRegistry == nil || len(skills) != 1 {
		return ""
	}
	name := strings.TrimSpace(skills[0].Name)
	if name == "" || strings.EqualFold(name, RouterNoneSkill) {
		return ""
	}
	def, ok := e.config.SkillRegistry.Find(name)
	if !ok {
		return ""
	}
	return tool.RenderSkillActivation(def, "")
}

func (e *Engine) runUserPromptHook(ctx context.Context, cfg agent.AgentConfig, prompt string) (string, bool, string) {
	if e.config.Hooks == nil {
		return prompt, false, ""
	}
	result, err := e.config.Hooks.Run(ctx, hook.Event{
		Name:    hook.EventUserPromptSubmit,
		AgentID: string(cfg.ID),
		WorkDir: cfg.WorkDir,
		Prompt:  prompt,
	})
	if err != nil {
		return prompt, false, err.Error()
	}
	if result.Decision == hook.DecisionBlock {
		return prompt, true, result.Message
	}
	if result.ModifiedPrompt != "" {
		prompt = result.ModifiedPrompt
	}
	return prompt, false, ""
}

func (e *Engine) runStopHook(ctx context.Context, cfg agent.AgentConfig) {
	if e.config.Hooks == nil {
		return
	}
	_, _ = e.config.Hooks.Run(ctx, hook.Event{
		Name:    hook.EventStop,
		AgentID: string(cfg.ID),
		WorkDir: cfg.WorkDir,
	})
}
