package engine

import (
	"context"
	"encoding/json"
	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	api "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/hook"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
	"github.com/solosw/solcode/internal/trigger"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLifecycleHooksAndExplicitEvent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash hooks")
	}
	dir := t.TempDir()
	events := map[hook.EventName][]hook.MatcherConfig{}
	for _, name := range []hook.EventName{"ThinkingStart", "ThinkingDelta", "ThinkingDone", "TextStart", "TextDelta", "TextDone", "ToolStart", "ToolDelta", "ToolDone", "Done", "UserCancel", "Error"} {
		command := `cat >> trace && echo >> trace`
		if name == hook.EventDone {
			command += ` && echo '{"emit":{"name":"test","prompt":"follow up"}}'`
		}
		events[name] = []hook.MatcherConfig{{Hooks: []hook.CommandConfig{{Command: command}}}}
	}
	reg := tool.NewRegistry()
	reg.Register(&backgroundTestTool{name: tool.ViewToolName, run: func(context.Context) *tool.ContentBlock { return tool.Result("ok") }})
	calls := 0
	client := backgroundTestClient(func(ctx context.Context, req api.MessageRequest) (*sdk.Message, error) {
		calls++
		if calls == 1 {
			req.OnThinkingDelta("visible")
			req.OnToolInputDelta("call", "View", "{")
			req.OnToolInputDelta("call", "View", "}")
			return backgroundMessage(t, backgroundCall("call", "View", map[string]any{})), nil
		}
		return backgroundMessage(t), nil
	})
	hooks := hook.NewRuntime(hook.Config{Events: events})
	e := NewEngine(Config{Tools: reg, Hooks: hooks, Client: client, Permissions: permission.NewService(permission.ModeBypass)})
	emitted := 0
	s := trigger.NewScheduler(dir, func(src, name, prompt string) error {
		emitted++
		if src != "hook" || name != "test" || prompt != "follow up" {
			t.Fatal(src, name, prompt)
		}
		return nil
	})
	defer s.Close()
	ctx := trigger.WithScheduler(t.Context(), s)
	req := RunRequest{SessionID: "session", AgentConfig: agent.AgentConfig{ID: "main", Prompt: "read", WorkDir: dir, MaxTurns: 4}}
	result := e.RunWithHistory(ctx, req)
	if result.AgentResult.Error != "" || calls != 2 || emitted != 1 {
		t.Fatal(result.AgentResult, calls, emitted)
	}
	cancelled, cancel := context.WithCancelCause(ctx)
	cancel(trigger.ErrUserCancel)
	e.RunWithHistory(cancelled, req)
	NewEngine(Config{Hooks: hooks}).RunWithHistory(ctx, req)
	b, err := os.ReadFile(filepath.Join(dir, "trace"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var ev hook.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err, line)
		}
		if ev.SessionID != "session" {
			t.Fatal(ev)
		}
		if ev.Name == hook.EventToolDone && (ev.ToolUseID != "call" || ev.ToolResult != "ok") {
			t.Fatal(ev)
		}
		got = append(got, string(ev.Name))
	}
	if strings.Join(got, " ") != "ThinkingStart ThinkingDelta ThinkingDone ToolStart ToolDelta ToolDelta ToolDone TextStart TextDelta TextDone Done UserCancel Error" {
		t.Fatal(got)
	}
}
