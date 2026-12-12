package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/solosw/solcode/internal/trigger"
)

type EventName string

const (
	EventTextStart     EventName = "TextStart"
	EventTextDelta     EventName = "TextDelta"
	EventTextDone      EventName = "TextDone"
	EventThinkingStart EventName = "ThinkingStart"
	EventThinkingDelta EventName = "ThinkingDelta"
	EventThinkingDone  EventName = "ThinkingDone"
	EventToolStart     EventName = "ToolStart"
	EventToolDelta     EventName = "ToolDelta"
	EventToolDone      EventName = "ToolDone"
	EventError         EventName = "Error"
	EventDone          EventName = "Done"
	EventUserCancel    EventName = "UserCancel"
)

const (
	EventSessionStart     EventName = "SessionStart"
	EventBeforeModelCall  EventName = "BeforeModelCall"
	EventUserPromptSubmit EventName = "UserPromptSubmit"
	EventPreToolUse       EventName = "PreToolUse"
	EventPostToolUse      EventName = "PostToolUse"
	EventNotification     EventName = "Notification"
	EventStop             EventName = "Stop"
)

type Decision string

const (
	DecisionAllow  Decision = "allow"
	DecisionModify Decision = "modify"
	DecisionBlock  Decision = "block"
)

type Config struct {
	Events map[EventName][]MatcherConfig `json:"events,omitempty"`
}

type MatcherConfig struct {
	Matcher string          `json:"matcher,omitempty"`
	Hooks   []CommandConfig `json:"hooks,omitempty"`
}

type CommandConfig struct {
	// Type is "command" (default) or "builtin".
	Type string `json:"type,omitempty"`
	// Command is the shell command for type=command.
	Command string `json:"command,omitempty"`
	// Name selects a built-in hook when type=builtin
	// (e.g. "compress_tool_result").
	Name      string `json:"name,omitempty"`
	TimeoutMS int    `json:"timeout_ms,omitempty"`
	FailMode  string `json:"fail_mode,omitempty"`
}

type Event struct {
	Delta      string          `json:"delta,omitempty"`
	Error      string          `json:"error,omitempty"`
	ToolUseID  string          `json:"tool_use_id,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
	Source     string          `json:"source,omitempty"`
	RunID      string          `json:"run_id,omitempty"`
	Name       EventName       `json:"event"`
	SessionID  string          `json:"session_id,omitempty"`
	MessageID  string          `json:"message_id,omitempty"`
	AgentID    string          `json:"agent_id,omitempty"`
	WorkDir    string          `json:"work_dir,omitempty"`
	Prompt     string          `json:"prompt,omitempty"`
	ToolName   string          `json:"tool_name,omitempty"`
	ToolInput  json.RawMessage `json:"tool_input,omitempty"`
	ToolResult any             `json:"tool_result,omitempty"`
	// OutputManaged means a parent tool supplies its own loss-aware output budget.
	// Other hooks still run; only the builtin lossy compressor honors this flag.
	OutputManaged bool `json:"output_managed,omitempty"`
}

type Result struct {
	Emit           *trigger.Spec   `json:"emit,omitempty"`
	Decision       Decision        `json:"decision,omitempty"`
	ModifiedPrompt string          `json:"modified_prompt,omitempty"`
	ModifiedInput  json.RawMessage `json:"modified_input,omitempty"`
	ModifiedResult any             `json:"modified_result,omitempty"`
	Message        string          `json:"message,omitempty"`
	SuppressOutput bool            `json:"suppress_output,omitempty"`
}

type Runtime struct {
	config Config
}

func NewRuntime(config Config) *Runtime {
	return &Runtime{config: config}
}

// Finish emits one terminal observation after the host's retries and persistence.
func (r *Runtime) Finish(ctx context.Context, ev Event, failure string) {
	ev.Name = EventDone
	if errors.Is(context.Cause(ctx), trigger.ErrUserCancel) {
		ev.Name = EventUserCancel
	} else if failure != "" || ctx.Err() != nil {
		ev.Name = EventError
		ev.Error = failure
		if ev.Error == "" {
			ev.Error = ctx.Err().Error()
		}
	}
	if !r.Enabled(ev.Name) {
		return
	}
	if ctx.Err() != nil {
		ctx = trigger.WithScheduler(context.WithoutCancel(ctx), nil)
	}
	if _, err := r.Run(ctx, ev); err != nil {
		log.Printf("%s hook: %v", ev.Name, err)
	}
}

func (r *Runtime) Enabled(name EventName) bool { return r != nil && len(r.config.Events[name]) > 0 }

func (r *Runtime) Run(ctx context.Context, event Event) (Result, error) {
	result := Result{Decision: DecisionAllow}
	groups := r.config.Events[event.Name]
	for _, group := range groups {
		if !matches(group.Matcher, event) {
			continue
		}
		for _, hook := range group.Hooks {
			hookType := strings.TrimSpace(hook.Type)
			if hookType == "" {
				hookType = "command"
			}

			var hookResult Result
			var err error
			switch hookType {
			case "command":
				hookResult, err = runCommandHook(ctx, hook, event)
			case "builtin":
				hookResult, err = runBuiltinHook(hook, event)
			default:
				return result, fmt.Errorf("unsupported hook type: %s", hook.Type)
			}
			if err != nil {
				if hook.FailMode == "open" {
					// Keep prior decision; do not abort the tool pipeline.
					continue
				}
				return result, err
			}
			if hookResult.Emit != nil && hookResult.Decision != DecisionBlock && trigger.Available(ctx) {
				spec := *hookResult.Emit
				if spec.Name == "" {
					spec.Name = string(event.Name)
				}
				if _, err := trigger.Schedule(ctx, "hook", spec); err != nil && hook.FailMode != "open" {
					return result, err
				}
			}
			if hookResult.Decision == "" {
				hookResult.Decision = DecisionAllow
			}
			result = hookResult
			if hookResult.ModifiedInput != nil {
				event.ToolInput = hookResult.ModifiedInput
			}
			if hookResult.ModifiedPrompt != "" {
				event.Prompt = hookResult.ModifiedPrompt
			}
			if hookResult.ModifiedResult != nil {
				event.ToolResult = hookResult.ModifiedResult
			}
			if hookResult.Decision == DecisionBlock {
				return result, nil
			}
		}
	}
	return result, nil
}

func matches(matcher string, event Event) bool {
	if matcher == "" || matcher == "*" {
		return true
	}
	target := event.ToolName
	if event.Name == EventUserPromptSubmit {
		target = event.Prompt
	}
	for _, part := range strings.Split(matcher, "|") {
		if strings.TrimSpace(part) == target {
			return true
		}
	}
	return false
}

func runCommandHook(ctx context.Context, config CommandConfig, event Event) (Result, error) {
	if config.Command == "" {
		return Result{Decision: DecisionAllow}, errors.New("hook command is required")
	}

	timeout := time.Duration(config.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	payload, err := json.Marshal(event)
	if err != nil {
		return Result{}, err
	}

	cmd := exec.CommandContext(execCtx, shellBin(), shellCommandArg(), config.Command)
	cmd.Stdin = strings.NewReader(string(payload))
	if event.WorkDir != "" {
		cmd.Dir = event.WorkDir
	}

	output, err := cmd.Output()
	if execCtx.Err() == context.DeadlineExceeded {
		return Result{}, execCtx.Err()
	}
	if err != nil {
		return Result{}, err
	}

	trimmed := strings.TrimSpace(string(output))
	if trimmed == "" {
		return Result{Decision: DecisionAllow}, nil
	}

	var result Result
	if err := json.Unmarshal([]byte(trimmed), &result); err != nil {
		return Result{}, err
	}
	// Reject obsolete timing fields instead of silently running a delayed event immediately.
	if result.Emit != nil {
		var raw struct {
			Emit json.RawMessage `json:"emit"`
		}
		if err := json.Unmarshal(output, &raw); err != nil {
			return Result{}, err
		}
		d := json.NewDecoder(strings.NewReader(string(raw.Emit)))
		d.DisallowUnknownFields()
		if err := d.Decode(result.Emit); err != nil {
			return Result{}, err
		}
	}
	if result.Decision == "" {
		result.Decision = DecisionAllow
	}
	return result, nil
}

func shellBin() string {
	if runtime.GOOS == "windows" {
		return "cmd"
	}
	return "bash"
}

func shellCommandArg() string {
	if runtime.GOOS == "windows" {
		return "/c"
	}
	return "-c"
}
