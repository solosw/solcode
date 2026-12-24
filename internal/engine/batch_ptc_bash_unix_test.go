//go:build !windows

package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/hook"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

func TestPTCEngineDetachedBashOutlivesScript(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	jobs := tool.NewBackgroundJobs(2)
	registry := tool.NewRegistry()
	registry.Register(tool.NewBatchToolWithPTC(tool.DefaultBatchLimits, true), tool.NewBashToolWithJobs(nil, jobs))
	calls := 0
	client := backgroundTestClient(func(_ context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
		calls++
		switch calls {
		case 1:
			// The shell can finish only after the next model request.
			code := `const r = await tools.Bash({command:"while [ ! -f release ]; do sleep 0.02; done; echo finished >> result; echo shell-complete", timeout:180000, run_in_background:true}); console.log(r);`
			return backgroundMessage(t, backgroundCall("ptc", tool.BatchToolName, map[string]any{"code": code})), nil
		case 2:
			texts := backgroundResultTexts(req.Messages, "ptc")
			if len(texts) != 1 || strings.Count(texts[0], "running_in_background") != 1 {
				t.Fatalf("missing or repeated background receipt: %v", texts)
			}
			if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		case 3:
			if !messagesContain(req.Messages, "shell-complete") || !messagesContain(req.Messages, "status: completed") {
				t.Error("shell result missing from completion")
			}
		default:
			t.Fatalf("unexpected model request %d", calls)
		}
		return backgroundMessage(t), nil
	})
	eng := NewEngine(Config{Client: client, Tools: registry, BackgroundTasksEnabled: true, MaxTurns: 4})
	result := eng.Run(ctx, agent.AgentConfig{ID: "main", Prompt: "test", WorkDir: dir})
	data, err := os.ReadFile(filepath.Join(dir, "result"))
	if result.Error != "" || err != nil || string(data) != "finished\n" || calls != 3 || len(jobs.RunningIDs()) != 0 {
		t.Fatalf("result=%+v requests=%d output=%q err=%v jobs=%v", result, calls, data, err, jobs.RunningIDs())
	}
}

func TestPTCEngineForegroundBashFailureWithLiveChild(t *testing.T) {
	for _, tc := range []struct{ name, code, want string }{
		{"exit", `console.log(await tools.Bash({command:"echo failed-command >&2; exit 7"}))`, "failed-command"},
		{"deadline", `console.log(await tools.Bash({command:"sleep 5",timeout:100}))`, "Command timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			runner := detachedTestRunner{started: make(chan struct{}), release: make(chan struct{})}
			coordinator := agent.NewCoordinator(runner)
			defer coordinator.Close()
			registry := tool.NewRegistry()
			registry.Register(tool.NewTaskTool(coordinator), tool.NewBatchToolWithPTC(tool.DefaultBatchLimits, true), tool.NewBashTool())
			calls := 0
			client := backgroundTestClient(func(_ context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
				calls++
				switch calls {
				case 1:
					return backgroundMessage(t,
						backgroundCall("spawn", tool.TaskToolName, map[string]any{"action": "spawn", "description": "child", "prompt": "work"}),
						backgroundCall("ptc", tool.BatchToolName, map[string]any{"code": tc.code})), nil
				case 2:
					// The child can only finish after the model sees the failed command.
					texts := backgroundResultTexts(req.Messages, "ptc")
					if len(texts) != 1 || !strings.Contains(texts[0], `"ok":false`) || !strings.Contains(texts[0], tc.want) {
						t.Errorf("missing PTC Bash error: %v", texts)
					}
					close(runner.release)
				case 3:
					if !messagesContain(req.Messages, "async-child-result") {
						t.Error("missing child result")
					}
				}
				return backgroundMessage(t), nil
			})
			eng := NewEngine(Config{Client: client, Tools: registry, Permissions: permission.NewService(permission.ModeUltra), BackgroundTasksEnabled: true, MaxTurns: 4})
			result := eng.Run(ctx, agent.AgentConfig{ID: "main", Prompt: "work", WorkDir: t.TempDir()})
			if result.Error != "" || calls != 3 {
				t.Fatalf("error=%q calls=%d", result.Error, calls)
			}
		})
	}
}

func TestPTCEngineCancelsRealBashAfterShellExit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	registry := tool.NewRegistry()
	registry.Register(tool.NewBatchToolWithPTC(tool.DefaultBatchLimits, true), tool.NewBashTool(), tool.NewWriteTool())
	var calls atomic.Int32
	client := backgroundTestClient(func(_ context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
		if calls.Add(1) == 1 {
			return backgroundMessage(t, backgroundCall("ptc", tool.BatchToolName, map[string]any{"code": `await tools.Bash({command:"sleep 5 & echo ready > ready"}); await tools.Write({path:"must-not-run",content:"x"});`})), nil
		}
		return backgroundMessage(t), nil
	})
	eng := NewEngine(Config{Client: client, Tools: registry, Hooks: hook.NewRuntime(hook.DefaultConfig()), MaxTurns: 3})
	done := make(chan RunResult, 1)
	go func() {
		done <- eng.RunWithHistory(ctx, RunRequest{AgentConfig: agent.AgentConfig{ID: "main", Prompt: "run PTC", WorkDir: dir}})
	}()
	deadline := time.After(2 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("PTC Bash did not start")
		case <-time.After(time.Millisecond):
		}
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case result := <-done:
		if result.AgentResult.Error != context.Canceled.Error() || calls.Load() != 1 {
			t.Fatalf("engine continued after cancellation: %+v calls=%d", result.AgentResult, calls.Load())
		}
		texts := backgroundResultTexts(result.Messages, "ptc")
		if len(texts) != 1 || !strings.Contains(texts[0], "context canceled") {
			t.Fatalf("canceled tool result not retained: %v", texts)
		}
	case <-time.After(time.Second):
		t.Fatal("engine stayed blocked in PTC Bash after cancellation")
	}
	if _, err := os.Stat(filepath.Join(dir, "must-not-run")); !os.IsNotExist(err) {
		t.Fatal("dependent mutation ran after cancellation")
	}
}
