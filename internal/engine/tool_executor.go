package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/solosw/solcode/internal/hook"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

type ToolCall struct {
	Name  string
	Input json.RawMessage
}

type ToolEnv struct {
	UseContext *tool.UseContext
	// OutputManaged delegates builtin compression to the parent BatchTool.
	// Permissions, checkpoints and all other hooks still run normally.
	OutputManaged bool
	// OnInvokeStart runs after permissions, validation, hooks, and checkpoint
	// setup. Foreground yielding must not time out an approval dialog.
	OnInvokeStart func()
}

type ToolResult struct {
	Content *tool.ContentBlock
	IsError bool
	// Background means the result is a scheduling acknowledgement, not a
	// terminal tool result. UI completion is emitted only when the job ends.
	Background bool
}

const (
	defaultToolTimeout = 2 * time.Minute
	// bashToolTimeout is slightly above Bash MaxTimeout (24h) so the executor
	// does not cancel a long auto-wait before the job's own lifetime ends.
	bashToolTimeout = 24*time.Hour + 30*time.Second
)

type ToolExecutor struct {
	registry    *tool.Registry
	hooks       *hook.Runtime
	permissions *permission.Service
	// guardrail is an optional advisory safety check. It never grants
	// permission: it can only escalate a call that permissions already allowed.
	guardrail ToolGuardrail
	// allowedTools, when non-empty, is a runtime allowlist checked before
	// invoke. It does NOT change the tools schema sent to the model — that
	// list stays on the shared core prefix for prompt-cache stability across
	// main and sub/task agents. Empty means unrestricted (subject to
	// permissions / guardrail).
	allowedTools   map[string]bool
	parentExecutor func(context.Context, ToolCall, *tool.UseContext) ToolResult
	readOnly       bool
}

// ToolGuardrail inspects a tool call before it runs. Implementations return an
// escalation message to block the call, or "" to let it proceed.
type ToolGuardrail interface {
	CheckToolCall(ctx context.Context, toolName string, input json.RawMessage) string
}

func NewToolExecutor(registry *tool.Registry, hooks *hook.Runtime) *ToolExecutor {
	return &ToolExecutor{registry: registry, hooks: hooks}
}

func NewToolExecutorWithPermissions(registry *tool.Registry, hooks *hook.Runtime, permissions *permission.Service) *ToolExecutor {
	return &ToolExecutor{registry: registry, hooks: hooks, permissions: permissions}
}

// WithGuardrail attaches an advisory safety check that runs after permissions
// allow a call and before the tool executes.
func (x *ToolExecutor) WithGuardrail(guardrail ToolGuardrail) *ToolExecutor {
	if x == nil {
		return nil
	}
	x.guardrail = guardrail
	return x
}

// WithAllowedTools restricts which tools may actually run. Names are matched
// case-sensitively against Tool.Name(). Empty/nil leaves execution unrestricted
// (the shared wire schema is unaffected either way). Allowing a wrapped coding
// tool also permits the BatchTool container; its children still obey this list.
func (x *ToolExecutor) WithAllowedTools(names []string) *ToolExecutor {
	if x == nil {
		return nil
	}
	if len(names) == 0 {
		x.allowedTools = nil
		return x
	}
	allow := make(map[string]bool, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		allow[name] = true
		// Wrapped primitives are absent from the model schema. Permit the
		// BatchTool container, but do not grant any additional child capability.
		if tool.BatchWrapped(name) {
			allow[tool.BatchToolName] = true
		}
	}
	if len(allow) == 0 {
		x.allowedTools = nil
		return x
	}
	x.allowedTools = allow
	return x
}

func timeoutForTool(selected tool.Tool) time.Duration {
	if selected == nil {
		return defaultToolTimeout
	}
	switch selected.Name() {
	case tool.TaskToolName, tool.SubagentToolName, tool.AskParentToolName:
		// Coordination may wait indefinitely for a parent decision. Do not
		// charge that wait against an outer executor deadline; run cancellation,
		// explicit Task wait bounds and individual child tool deadlines still apply.
		return 0
	case tool.AskUserToolName:
		// AskUser waits on a human dialog; keep the executor ceiling above the
		// tool's own AskUserTimeout so the tool can fall back to Jev first.
		return time.Duration(tool.AskUserTimeout)*time.Second + 30*time.Second
	case tool.BatchToolName:
		// Allow the outer batch to wait for long-running children; each child
		// still uses its individual executor timeout.
		return bashToolTimeout
	case tool.BashToolName:
		// Foreground short runs and long auto-waits share MaxTimeout (24h).
		return bashToolTimeout
	default:
		return defaultToolTimeout
	}
}

func (x *ToolExecutor) Execute(ctx context.Context, call ToolCall, env ToolEnv) ToolResult {
	if err := ctx.Err(); err != nil {
		return ToolResult{Content: tool.ErrorResult(err.Error()), IsError: true}
	}
	child := x.parentExecutor != nil || env.UseContext != nil && (env.UseContext.AgentRole == "task" || env.UseContext.AgentRole == "sub")
	if call.Name == tool.EventToolName && (x.parentExecutor != nil || env.UseContext == nil || (env.UseContext.AgentRole != "" && env.UseContext.AgentRole != "main")) {
		return ToolResult{Content: tool.ErrorResult("Event requires a main session"), IsError: true}
	}
	if x.parentExecutor != nil && !localWorkerContextTool(call.Name) {
		return x.parentExecutor(ctx, call, env.UseContext)
	}
	selected := x.registry.Find(call.Name)
	if selected == nil {
		content := tool.ErrorResult(fmt.Sprintf("tool not found: %s", call.Name))
		return ToolResult{Content: content, IsError: true}
	}

	// Check canonical names (including aliases) before any local hook runs.
	if x.permissions.Mode() == permission.ModeBot && !permission.BotToolVisible(selected.Name(), child) {
		return ToolResult{Content: tool.ErrorResult(fmt.Sprintf("%s is unavailable to this agent in bot mode", selected.Name())), IsError: true}
	}
	input := call.Input
	if x.readOnly && selected.Name() != tool.BatchToolName && !childCoordinationTool(selected.Name(), input) && !selected.IsReadOnly(input) {
		return ToolResult{Content: tool.ErrorResult("this agent role permits only read-only tools"), IsError: true}
	}
	if x.hooks != nil {
		result, err := x.hooks.Run(ctx, hook.Event{
			Name:      hook.EventPreToolUse,
			WorkDir:   env.UseContext.WorkDir,
			ToolName:  call.Name,
			ToolInput: input,
		})
		if err != nil {
			content := tool.ErrorResult("pre-tool hook failed: " + err.Error())
			return ToolResult{Content: content, IsError: true}
		}
		if result.Decision == hook.DecisionBlock {
			content := tool.ErrorResult(result.Message)
			return ToolResult{Content: content, IsError: true}
		}
		if result.ModifiedInput != nil {
			input = result.ModifiedInput
		}
	}

	if x.readOnly && selected.Name() != tool.BatchToolName && !childCoordinationTool(selected.Name(), input) && !selected.IsReadOnly(input) {
		return ToolResult{Content: tool.ErrorResult("this agent role permits only read-only tools"), IsError: true}
	}
	if x.permissions != nil {
		decision := x.permissions.CheckForAgent(selected, input, child)
		if !decision.Allowed {
			content := tool.ErrorResult(decision.Reason)
			return ToolResult{Content: content, IsError: true}
		}
	}

	// Runtime allowlist (sub/task AllowedTools). Checked after the global
	// permission service so plan-mode / bypass still apply, but before
	// validate/invoke. Schema on the wire is intentionally unaffected.
	if len(x.allowedTools) > 0 && !x.allowedTools[call.Name] && !childCoordinationTool(selected.Name(), input) {
		content := tool.ErrorResult(fmt.Sprintf(
			"tool %q is not in this agent's allowed_tools (runtime permission; schema still lists the shared core set)",
			call.Name,
		))
		return ToolResult{Content: content, IsError: true}
	}

	if err := selected.ValidateInput(ctx, input); err != nil {
		content := tool.ErrorResult("invalid parameters: " + err.Error())
		return ToolResult{Content: content, IsError: true}
	}

	// Advisory safety net. It runs only after permissions allowed the call, and
	// it can only withhold the call, never approve one permissions rejected.
	if x.guardrail != nil && x.permissions.Mode() != permission.ModeBot {
		if message := x.guardrail.CheckToolCall(ctx, call.Name, input); message != "" {
			return ToolResult{Content: tool.ErrorResult(message), IsError: true}
		}
	}

	// Approval and hooks may have waited while the owning prompt was canceled.
	// A late approval must not start another tool or capture its checkpoints.
	if err := ctx.Err(); err != nil {
		return ToolResult{Content: tool.ErrorResult(err.Error()), IsError: true}
	}
	if env.UseContext != nil && env.UseContext.CheckCheckpoint != nil && (tool.CheckpointableFileTool(selected.Name()) || tool.FingerprintCheckpointTool(selected.Name())) {
		if err := env.UseContext.CheckCheckpoint(); err != nil {
			return ToolResult{Content: tool.ErrorResult(err.Error()), IsError: true}
		}
	}
	if err := captureCheckpointBeforeInvoke(ctx, selected, input, env.UseContext); err != nil {
		return ToolResult{Content: tool.ErrorResult("checkpoint capture failed before tool execution: " + err.Error()), IsError: true}
	}
	beforeFP := captureFingerprintBeforeInvoke(selected, env.UseContext)

	toolCtx, cancel := context.WithCancel(ctx)
	if timeout := timeoutForTool(selected); timeout > 0 {
		cancel()
		toolCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	if env.OnInvokeStart != nil {
		env.OnInvokeStart()
	}
	content, err := selected.Invoke(toolCtx, env.UseContext, input)
	if err != nil {
		switch {
		case toolCtx.Err() == context.Canceled:
			content = tool.ErrorResult("tool canceled")
		case toolCtx.Err() == context.DeadlineExceeded:
			content = tool.ErrorResult(fmt.Sprintf("tool timed out after %s", timeoutForTool(selected).Round(time.Second)))
		default:
			content = tool.ErrorResult(err.Error())
		}
	}
	if content == nil {
		content = tool.ErrorResult("tool returned nil result")
	}
	if err := captureFingerprintAfterInvoke(selected, env.UseContext, beforeFP); err != nil {
		return ToolResult{Content: tool.ErrorResult("checkpoint capture failed after tool execution: " + err.Error()), IsError: true}
	}
	if x.hooks != nil {
		result, err := x.hooks.Run(ctx, hook.Event{
			Name:          hook.EventPostToolUse,
			WorkDir:       env.UseContext.WorkDir,
			ToolName:      call.Name,
			ToolInput:     input,
			ToolResult:    content,
			OutputManaged: env.OutputManaged,
		})
		if err != nil {
			postHookError := tool.ErrorResult("post-tool hook failed: " + err.Error())
			return ToolResult{Content: postHookError, IsError: true}
		}
		if result.Decision == hook.DecisionBlock {
			blocked := tool.ErrorResult(result.Message)
			return ToolResult{Content: blocked, IsError: true}
		}
		if result.ModifiedResult != nil {
			content = hook.ApplyModifiedResult(content, result.ModifiedResult)
		}
	}
	return ToolResult{Content: content, IsError: content.IsError}
}

func captureCheckpointBeforeInvoke(ctx context.Context, selected tool.Tool, input json.RawMessage, uctx *tool.UseContext) error {
	if selected == nil || uctx == nil || uctx.CaptureCheckpoint == nil {
		return nil
	}
	if !tool.CheckpointableFileTool(selected.Name()) {
		return nil
	}
	capture := func(path string, content *string) error {
		if uctx.PrepareCheckpoint != nil {
			return uctx.PrepareCheckpoint(path, content)
		}
		uctx.CaptureCheckpoint(path, content)
		return nil
	}
	for _, path := range tool.PathsForCheckpoint(selected.Name(), input) {
		abs := tool.ResolvePath(uctx, path)
		if strings.TrimSpace(abs) == "" {
			continue
		}
		data, err := tool.ReadTextFileContent(ctx, uctx, abs)
		if err != nil {
			if os.IsNotExist(err) {
				if err := capture(abs, nil); err != nil {
					return err
				}
			}
			continue
		}
		text := string(data)
		if err := capture(abs, &text); err != nil {
			return err
		}
	}
	return nil
}

func captureFingerprintBeforeInvoke(selected tool.Tool, uctx *tool.UseContext) map[string]tool.FileFingerprint {
	if selected == nil || uctx == nil || uctx.CaptureCheckpoint == nil {
		return nil
	}
	if !tool.FingerprintCheckpointTool(selected.Name()) {
		return nil
	}
	// Prefer the turn-start baseline so create→delete within the turn nets out.
	if uctx.FingerprintBaseline != nil {
		return uctx.FingerprintBaseline
	}
	before, err := tool.SnapshotWorkDir(uctx.WorkDir, tool.FingerprintOptions{ExcludeDir: uctx.FingerprintExcludeDir}, true)
	if err != nil || before == nil {
		return map[string]tool.FileFingerprint{}
	}
	return before
}

func captureFingerprintAfterInvoke(selected tool.Tool, uctx *tool.UseContext, before map[string]tool.FileFingerprint) error {
	if selected == nil || uctx == nil || uctx.CaptureCheckpoint == nil || before == nil {
		return nil
	}
	if !tool.FingerprintCheckpointTool(selected.Name()) {
		return nil
	}
	after, err := tool.SnapshotWorkDir(uctx.WorkDir, tool.FingerprintOptions{ExcludeDir: uctx.FingerprintExcludeDir}, false)
	if err != nil {
		return err
	}
	if uctx.CheckCheckpoint != nil {
		if err := uctx.CheckCheckpoint(); err != nil {
			return err
		}
	}
	changed := map[string]bool{}
	for _, change := range tool.DiffFingerprints(before, after) {
		abs := tool.ResolvePath(uctx, change.Path)
		if strings.TrimSpace(abs) == "" {
			continue
		}
		if uctx.FingerprintBaseline != nil && uctx.CaptureBaselineCheckpoint != nil {
			if err := uctx.CaptureBaselineCheckpoint(abs, before[change.Path].Exists); err != nil {
				return err
			}
		} else {
			uctx.CaptureCheckpoint(abs, change.Content)
		}
		changed[change.Path] = true
	}
	// With a turn-start baseline, drop sticky captures that now match baseline
	// again (create-then-delete temps, or mutate-then-restore).
	if uctx.FingerprintBaseline == nil || uctx.UncaptureCheckpoint == nil || uctx.ListCheckpointPaths == nil {
		return nil
	}
	for _, path := range uctx.ListCheckpointPaths() {
		if changed[path] {
			continue
		}
		if fingerprintsMatch(before[path], after[path]) {
			abs := tool.ResolvePath(uctx, path)
			if strings.TrimSpace(abs) == "" {
				continue
			}
			uctx.UncaptureCheckpoint(abs)
		}
	}
	return nil
}

func fingerprintsMatch(before, after tool.FileFingerprint) bool {
	beforeExists := before.Exists
	afterExists := after.Exists
	if !beforeExists && !afterExists {
		return true
	}
	if beforeExists != afterExists {
		return false
	}
	return before.Hash == after.Hash
}
