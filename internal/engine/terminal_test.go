package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

type terminalRunnerFunc func(context.Context, *tool.UseContext, string, []string) (*tool.ContentBlock, error)

func (f terminalRunnerFunc) Run(ctx context.Context, uctx *tool.UseContext, command string, args []string) (*tool.ContentBlock, error) {
	return f(ctx, uctx, command, args)
}

func TestClientTerminalPreservesBackgroundScheduling(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var executions atomic.Int32
	runner := terminalRunnerFunc(func(ctx context.Context, uctx *tool.UseContext, command string, args []string) (*tool.ContentBlock, error) {
		executions.Add(1)
		if uctx.MessageID != "long" || uctx.RunID != "main-run" || command == "" || len(args) != 2 {
			t.Errorf("terminal identity=%+v command=%s args=%v", uctx, command, args)
		}
		select {
		case <-release:
			return tool.Result("client terminal completed"), nil
		case <-ctx.Done():
			return tool.ErrorResult(ctx.Err().Error()), nil
		}
	})
	registry := tool.NewRegistry()
	registry.Register(tool.NewBashTool(), &backgroundTestTool{name: tool.ViewToolName, run: func(context.Context) *tool.ContentBlock { return tool.Result("independent work") }})
	calls, completions := 0, 0
	client := backgroundTestClient(func(_ context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
		calls++
		switch calls {
		case 1:
			return backgroundMessage(t, backgroundCall("long", tool.BashToolName, map[string]any{"command": "echo remote", "run_in_background": true})), nil
		case 2:
			texts := backgroundResultTexts(req.Messages, "long")
			if len(texts) != 1 || !strings.Contains(texts[0], "running_in_background") {
				t.Errorf("missing background ack: %v", texts)
			}
			return backgroundMessage(t, backgroundCall("independent", tool.ViewToolName, map[string]any{})), nil
		case 3:
			if texts := backgroundResultTexts(req.Messages, "independent"); len(texts) != 1 || texts[0] != "independent work" {
				t.Errorf("independent work did not complete: %v", texts)
			}
			unblock()
			return backgroundMessage(t), nil
		case 4:
			if !messagesContain(req.Messages, "client terminal completed") || !messagesContain(req.Messages, "status: completed") {
				t.Error("missing terminal completion notification")
			}
			return backgroundMessage(t), nil
		default:
			return nil, fmt.Errorf("unexpected model polling: %d", calls)
		}
	})
	eng := NewEngine(Config{Client: client, Tools: registry, TerminalRunner: runner, BackgroundTasksEnabled: true, BackgroundYieldAfter: time.Hour, MaxTurns: 8,
		OnToolDone: func(name, output string, isError bool, id string) {
			if id == "long" {
				completions++
				if isError || output != "client terminal completed" {
					t.Errorf("completion=%q error=%v", output, isError)
				}
			}
		},
	})
	result := eng.Run(ctx, agent.AgentConfig{ID: "main", RunID: "main-run", Role: agent.AgentRoleMain, Prompt: "work", WorkDir: t.TempDir()})
	if result.Error != "" || executions.Load() != 1 || calls != 4 || completions != 1 {
		t.Fatalf("result=%+v executions=%d requests=%d completions=%d", result, executions.Load(), calls, completions)
	}
}

func TestPTCBashContinuesPastScriptDeadline(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		t.Run(fmt.Sprintf("explicit=%v", explicit), func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var executions atomic.Int32
				runner := terminalRunnerFunc(func(ctx context.Context, uctx *tool.UseContext, _ string, _ []string) (*tool.ContentBlock, error) {
					executions.Add(1)
					if deadline, ok := ctx.Deadline(); !ok || deadline.Sub(start) != 3*time.Minute {
						t.Errorf("Bash deadline = %v, want 3m", deadline.Sub(start))
					}
					select {
					case <-time.After(150 * time.Second):
						return tool.Result("long regression finished"), nil
					case <-ctx.Done():
						return tool.ErrorResult(ctx.Err().Error()), nil
					}
				})
				registry := tool.NewRegistry()
				registry.Register(tool.NewBatchToolWithPTC(tool.DefaultBatchLimits, true), tool.NewBashTool())
				calls := 0
				client := backgroundTestClient(func(_ context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
					calls++
					switch calls {
					case 1:
						code := fmt.Sprintf(`const r=await tools.Bash({command:"regression", timeout:180000, run_in_background:%t}); console.log(r.content); if (!%t) await tools.Bash({command:"dependent"});`, explicit, explicit)
						return backgroundMessage(t, backgroundCall("ptc", tool.BatchToolName, map[string]any{"code": code})), nil
					case 2:
						texts := backgroundResultTexts(req.Messages, "ptc")
						if len(texts) != 1 || !strings.Contains(texts[0], "running_in_background") || !strings.Contains(texts[0], "task_id:") || strings.Contains(texts[0], "PTC cancelled") {
							t.Errorf("missing handoff: %v", texts)
						}
						if elapsed := time.Since(start); explicit && elapsed != 0 || !explicit && elapsed != 2*time.Minute {
							t.Errorf("unexpected yield after %v", elapsed)
						}
					case 3:
						if !messagesContain(req.Messages, "long regression finished") || !messagesContain(req.Messages, "status: completed") || len(backgroundResultTexts(req.Messages, "ptc")) != 1 {
							t.Error("missing completion or duplicate batch result")
						}
					default:
						t.Fatalf("unexpected request %d", calls)
					}
					return backgroundMessage(t), nil
				})
				eng := NewEngine(Config{Client: client, Tools: registry, TerminalRunner: runner, BackgroundTasksEnabled: true, MaxTurns: 5})
				result := eng.Run(t.Context(), agent.AgentConfig{ID: "main", Prompt: "run PTC", WorkDir: dir})
				if result.Error != "" || calls != 3 || executions.Load() != 1 {
					t.Fatalf("result=%+v requests=%d executions=%d", result, calls, executions.Load())
				}
			})
		})
	}
}

func TestBashFailureDuringReplyResumesModel(t *testing.T) {
	for _, mode := range []permission.Mode{permission.ModeBypass, permission.ModeUltra} {
		for _, ptc := range []bool{false, true} {
			for _, timeout := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/ptc=%t/timeout=%t", mode, ptc, timeout), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						registry := tool.NewRegistry()
						registry.Register(tool.NewBatchToolWithPTC(tool.DefaultBatchLimits, true), tool.NewBashTool())
						want := "exit code 7"
						if timeout {
							want = "Command timed out"
						}
						runner := terminalRunnerFunc(func(ctx context.Context, _ *tool.UseContext, _ string, _ []string) (*tool.ContentBlock, error) {
							if timeout {
								<-ctx.Done()
								if ctx.Err() != context.DeadlineExceeded {
									t.Errorf("unexpected cancellation: %v", ctx.Err())
								}
							} else {
								time.Sleep(500 * time.Millisecond)
							}
							return tool.ErrorResult(want), nil
						})
						calls, failures := 0, 0
						client := backgroundTestClient(func(_ context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
							calls++
							switch calls {
							case 1:
								if ptc {
									return backgroundMessage(t, backgroundCall("job", tool.BatchToolName, map[string]any{"code": `await tools.Bash({command:"test",timeout:1000,run_in_background:true})`})), nil
								}
								return backgroundMessage(t, backgroundCall("job", tool.BashToolName, map[string]any{"command": "test", "timeout": 1000, "run_in_background": true})), nil
							case 2:
								if texts := backgroundResultTexts(req.Messages, "job"); len(texts) != 1 || !strings.Contains(texts[0], "running_in_background") {
									t.Errorf("missing background receipt: %v", texts)
								}
								time.Sleep(2 * time.Second) // Bash finishes while the model is replying.
							case 3:
								if !messagesContain(req.Messages, "status: failed") || !messagesContain(req.Messages, want) || len(backgroundResultTexts(req.Messages, "job")) != 1 {
									t.Error("missing failure or duplicate tool result")
								}
							default:
								t.Fatalf("unexpected request %d", calls)
							}
							return backgroundMessage(t), nil
						})
						eng := NewEngine(Config{Client: client, Tools: registry, TerminalRunner: runner, Permissions: permission.NewService(mode), BackgroundTasksEnabled: true,
							OnToolDone: func(name, output string, failed bool, _ string) {
								if name == tool.BashToolName && failed && output == want {
									failures++
								}
							},
						})
						result := eng.Run(t.Context(), agent.AgentConfig{ID: "main", Prompt: "work"})
						if result.Error != "" || calls != 3 || failures != 1 {
							t.Fatalf("error=%q model calls=%d Bash failures=%d", result.Error, calls, failures)
						}
					})
				})
			}
		}
	}
}

func TestPTCBashSchedulingBoundaries(t *testing.T) {
	for _, scenario := range []string{"denied", "disabled", "cancel", "command timeout", "foreground"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				registry := tool.NewRegistry()
				registry.Register(tool.NewBatchToolWithPTC(tool.DefaultBatchLimits, true), tool.NewBashTool())
				permissions := permission.NewService(permission.ModeBypass)
				if scenario == "denied" {
					permissions.DenyTool(tool.BashToolName)
				}
				ended := make(chan error, 1)
				runner := terminalRunnerFunc(func(ctx context.Context, _ *tool.UseContext, _ string, _ []string) (*tool.ContentBlock, error) {
					if scenario == "disabled" || scenario == "foreground" {
						time.Sleep(15 * time.Second)
						ended <- nil
						return tool.Result("foreground result"), nil
					}
					<-ctx.Done()
					ended <- ctx.Err()
					return tool.ErrorResult(ctx.Err().Error()), nil
				})
				calls := 0
				client := backgroundTestClient(func(_ context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
					calls++
					if calls == 1 {
						code := fmt.Sprintf(`const r=await tools.Bash({command:"test",timeout:180000,run_in_background:%t}); if(!r.ok || %t) console.log(r.content);`, scenario != "foreground", scenario == "disabled" || scenario == "foreground")
						return backgroundMessage(t, backgroundCall("ptc", tool.BatchToolName, map[string]any{"code": code})), nil
					}
					if calls == 2 {
						texts := backgroundResultTexts(req.Messages, "ptc")
						want := "running_in_background"
						switch scenario {
						case "denied":
							want = "tool denied"
						case "disabled", "foreground":
							want = "foreground result"
						case "cancel":
							synctest.Wait()
							cancel()
						}
						if len(texts) != 1 || !strings.Contains(texts[0], want) {
							t.Errorf("batch = %v, want %q", texts, want)
						}
					} else if calls != 3 || scenario != "command timeout" || !messagesContain(req.Messages, "status: failed") {
						t.Errorf("unexpected completion at request %d", calls)
					}
					return backgroundMessage(t), nil
				})
				activities := map[string]string{}
				eng := NewEngine(Config{Client: client, Tools: registry, TerminalRunner: runner, Permissions: permissions, BackgroundTasksEnabled: scenario != "disabled", MaxTurns: 4,
					OnToolStart: func(name string, _ json.RawMessage, id string) {
						if activities[id] != "" {
							t.Errorf("reused activity %s", id)
						}
						activities[id] = name
					},
					OnToolDone: func(name, output string, failed bool, id string) {
						if activities[id] != name {
							t.Errorf("unexpected completion %s %s", name, id)
						}
						delete(activities, id)
					},
				})
				eng.Run(ctx, agent.AgentConfig{ID: "main", Prompt: "work", WorkDir: dir})
				synctest.Wait()
				if len(activities) != 0 || calls < 2 {
					t.Fatalf("unfinished activities=%v calls=%d", activities, calls)
				}
				if scenario == "denied" {
					if len(ended) > 0 {
						t.Fatal("denied command ran")
					}
					return
				}
				want := map[string]error{"cancel": context.Canceled, "command timeout": context.DeadlineExceeded}[scenario]
				select {
				case got := <-ended:
					if got != want {
						t.Errorf("terminal ended with %v, want %v", got, want)
					}
				default:
					t.Fatal("terminal did not finish")
				}
			})
		})
	}
}

func TestClientTerminalReachesSubagent(t *testing.T) {
	calls := 0
	runner := terminalRunnerFunc(func(ctx context.Context, uctx *tool.UseContext, command string, args []string) (*tool.ContentBlock, error) {
		calls++
		if uctx.AgentID != "child" || uctx.RunID != "child-run" || uctx.AgentRole != "task" || uctx.MessageID != "child-bash" {
			t.Errorf("child identity=%+v", uctx)
		}
		return tool.Result("child terminal output"), nil
	})
	registry := tool.NewRegistry()
	registry.Register(tool.NewBashTool())
	client := &persistentClient{respond: func(index int, req cpanthropic.MessageRequest) (*sdk.Message, error) {
		if index == 0 {
			return backgroundMessage(t, backgroundCall("child-bash", tool.BashToolName, map[string]any{"command": "echo child"})), nil
		}
		if texts := backgroundResultTexts(req.Messages, "child-bash"); len(texts) != 1 || texts[0] != "child terminal output" {
			t.Errorf("missing child tool result: %v", texts)
		}
		return backgroundMessage(t), nil
	}}
	eng := NewEngine(Config{Client: client, Tools: registry, TerminalRunner: runner, MaxTurns: 3})
	result := eng.Run(t.Context(), agent.AgentConfig{ID: "child", RunID: "child-run", ParentID: "main", Role: agent.AgentRoleTask, Prompt: "inspect", WorkDir: t.TempDir()})
	if result.Error != "" || calls != 1 {
		t.Fatalf("result=%+v calls=%d", result, calls)
	}
}
