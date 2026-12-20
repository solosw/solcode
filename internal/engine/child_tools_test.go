package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/contextcompression"
	"github.com/solosw/solcode/internal/hook"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

type childProbeTool struct {
	timeoutTestTool
	readOnly bool
	invoke   func(*tool.UseContext)
}

func (p childProbeTool) IsReadOnly(json.RawMessage) bool { return p.readOnly }
func (p childProbeTool) Invoke(_ context.Context, uctx *tool.UseContext, _ json.RawMessage) (*tool.ContentBlock, error) {
	if p.invoke != nil {
		p.invoke(uctx)
	}
	return tool.Result("called"), nil
}

func TestWorkerToolDelegatesBeforeLocalSideEffects(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(childProbeTool{timeoutTestTool: timeoutTestTool{name: "Probe"}, invoke: func(*tool.UseContext) { t.Fatal("invoked local worker tool") }})
	permissions := permission.NewService(permission.ModeBypass)
	permissions.DenyTool("Probe")
	hooks := hook.NewRuntime(hook.Config{Events: map[hook.EventName][]hook.MatcherConfig{hook.EventPreToolUse: {{Matcher: "Probe", Hooks: []hook.CommandConfig{{Type: "command", Command: "exit 71"}}}}}})
	called := 0
	executor := NewToolExecutorWithPermissions(reg, hooks, permissions).WithAllowedTools([]string{"Other"}).withParentExecutor(func(_ context.Context, call ToolCall, uctx *tool.UseContext) ToolResult {
		called++
		if call.Name != "Probe" || uctx.MessageID != "message" {
			t.Fatal("lost delegated call context")
		}
		return ToolResult{Content: tool.Result("host result")}
	})
	out := executor.Execute(t.Context(), ToolCall{Name: "Probe", Input: json.RawMessage(`{}`)}, ToolEnv{UseContext: &tool.UseContext{MessageID: "message", WorkDir: t.TempDir(), CheckCheckpoint: func() error { t.Fatal("local checkpoint"); return nil }}})
	if out.IsError || out.Content.Text != "host result" || called != 1 {
		t.Fatalf("result=%+v calls=%d", out, called)
	}
}

func TestWorkerConversationControlRemainsLocal(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(tool.ContextTools(nil)...)
	executor := NewToolExecutor(reg, nil).withParentExecutor(func(context.Context, ToolCall, *tool.UseContext) ToolResult {
		t.Fatal("conversation control delegated")
		return ToolResult{}
	})
	uctx := &tool.UseContext{ContextControl: func(_ context.Context, name string, _ contextcompression.Request) (any, error) {
		return map[string]string{"owner": "worker", "name": name}, nil
	}}
	out := executor.Execute(t.Context(), ToolCall{Name: tool.ACPStatusToolName, Input: json.RawMessage(`{}`)}, ToolEnv{UseContext: uctx})
	if out.IsError || !strings.Contains(out.Content.Text, "worker") {
		t.Fatalf("local context failed: %+v", out)
	}
}

func TestEngineRunPropagatesHostSwarmToDelegatedTool(t *testing.T) {
	dir := t.TempDir()
	group := agent.SwarmContext{ID: "host-swarm", ProjectDir: dir, WorkspaceMode: agent.WorkspaceEmpty}
	registry := tool.NewRegistry()
	registry.Register(childProbeTool{timeoutTestTool: timeoutTestTool{name: "Probe"}, invoke: func(*tool.UseContext) { t.Fatal("worker invoked local tool") }})
	client := &persistentClient{respond: func(index int, req cpanthropic.MessageRequest) (*sdk.Message, error) {
		if index == 0 {
			return backgroundMessage(t, backgroundCall("call-probe", "Probe", map[string]any{})), nil
		}
		return backgroundMessage(t), nil
	}}
	delegated := 0
	eng := NewEngine(Config{Client: client, Tools: registry, ModelName: "chat", MaxTurns: 3, ParentToolExecutor: func(_ context.Context, call ToolCall, uctx *tool.UseContext) ToolResult {
		delegated++
		if uctx.SwarmID != group.ID || uctx.ProjectDir != dir || uctx.WorkDir != dir || uctx.WorkspaceMode != group.WorkspaceMode || uctx.MessageID != "call-probe" {
			t.Fatalf("host swarm not propagated: %+v", uctx)
		}
		return ToolResult{Content: tool.Result("delegated")}
	}})
	result := eng.Run(agent.WithSwarm(t.Context(), group), agent.AgentConfig{ID: "main", Role: agent.AgentRoleMain, WorkDir: dir, Prompt: "run delegated tool"})
	if result.Error != "" || delegated != 1 {
		t.Fatalf("run=%+v delegated=%d", result, delegated)
	}
}

func TestExecuteChildToolRebuildsIdentityAndUsesLivePermissions(t *testing.T) {
	reg := tool.NewRegistry()
	permissions := permission.NewService(permission.ModeBypass)
	project, workspace := t.TempDir(), t.TempDir()
	cfg := agent.AgentConfig{ID: "child", RunID: "run-current", Role: agent.AgentRoleTask, AgentType: "worker", WorkDir: workspace, ProjectDir: project, SwarmID: "swarm", WorkspaceMode: agent.WorkspaceEmpty, AllowedTools: []string{"Probe"}}
	invoked := 0
	reg.Register(childProbeTool{timeoutTestTool: timeoutTestTool{name: "Probe"}, readOnly: true, invoke: func(uctx *tool.UseContext) {
		invoked++
		if uctx.AgentID != "child" || uctx.SessionID != "child" || uctx.RunID != "run-current" || uctx.AgentRole != "task" || uctx.WorkDir != workspace || uctx.ProjectDir != project || uctx.SwarmID != "swarm" || uctx.PermissionMode != "bypass" || uctx.MessageID != "message-current" {
			t.Fatalf("spoofed identity: %+v", uctx)
		}
		if len(uctx.AllowedTools) != 1 || uctx.AllowedTools[0] != "Probe" {
			t.Fatal("spoofed tool ceiling")
		}
		if uctx.TextFileSystem != nil || uctx.TerminalRunner != nil {
			t.Fatal("worker callbacks accepted")
		}
	}})
	eng := NewEngine(Config{Tools: reg, Permissions: permissions})
	wire := &tool.UseContext{AgentID: "main", SessionID: "other-session", RunID: "other-run", AgentRole: "main", WorkDir: project, ProjectDir: workspace, SwarmID: "other-swarm", PermissionMode: "ultra", AllowedTools: []string{"Write"}, MessageID: "message-current", BatchDispatch: func(context.Context, string, json.RawMessage) (*tool.ContentBlock, error) {
		t.Fatal("wire dispatch invoked")
		return nil, nil
	}}
	call := ToolCall{Name: "Probe", Input: json.RawMessage(`{}`)}
	if out := eng.ExecuteChildTool(t.Context(), cfg, call, wire); out.IsError {
		t.Fatal(out.Content.Text)
	}
	permissions.DenyTool("Probe")
	if out := eng.ExecuteChildTool(t.Context(), cfg, call, wire); !out.IsError || !strings.Contains(out.Content.Text, "denied") {
		t.Fatalf("live permission ignored: %+v", out)
	}
	if invoked != 1 {
		t.Fatalf("invocations=%d", invoked)
	}
}

func TestBotAskUserIsInteractiveOnlyForMain(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(tool.NewAskUserTool())
	perms := permission.NewService(permission.ModeBot)
	perms.SetAskFunc(func(name, _ string) bool { t.Fatalf("unexpected permission dialog for %s", name); return false })
	executor := NewToolExecutorWithPermissions(reg, nil, perms)
	calls := 0
	u := &tool.UseContext{WorkDir: t.TempDir(), AskUser: func(_ context.Context, params tool.AskUserParams) (map[string]string, error) {
		calls++
		return map[string]string{params.Questions[0].Question: "second"}, nil
	}}
	call := ToolCall{Name: tool.AskUserToolName, Input: json.RawMessage(`{"questions":[{"question":"Which?","options":[{"label":"first"},{"label":"second"}]}]}`)}
	for _, role := range []string{"task", "sub", "main"} {
		u.AgentRole = role
		out := executor.Execute(t.Context(), call, ToolEnv{UseContext: u})
		if role == "main" {
			if out.IsError || calls != 1 || !strings.Contains(out.Content.Text, "second") {
				t.Fatalf("main answer: %+v calls=%d", out.Content, calls)
			}
		} else if !out.IsError || calls != 0 {
			t.Fatalf("child %s got an answer: %+v", role, out.Content)
		}
	}
}

func TestBotHostEnforcesCallerAndSkipsApprovals(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(tool.NewBatchToolWithPTC(tool.DefaultBatchLimits, true), tool.NewAskUserTool(), tool.NewWriteTool(), tool.NewTaskTool(nil))
	perms := permission.NewService(permission.ModeBot)
	perms.SetAskFunc(func(name, _ string) bool { t.Errorf("unexpected approval for %s", name); return false })
	eng := NewEngine(Config{Tools: reg, Permissions: perms, Guardrail: ptcTestGuardrail{}})
	dir := t.TempDir()
	cfg := agent.AgentConfig{ID: "child", RunID: "run", Role: agent.AgentRoleTask, AgentType: "worker", WorkDir: dir}
	wire := &tool.UseContext{AgentRole: "main", PermissionMode: "ultra"}
	for _, name := range []string{"AskUser", "AskUserQuestion", "Task"} {
		perms.AllowTool(name)
		out := eng.ExecuteChildTool(t.Context(), cfg, ToolCall{Name: name, Input: json.RawMessage(`{"action":"spawn"}`)}, wire)
		if !out.IsError || !strings.Contains(strings.ToLower(out.Content.Text), "bot") {
			t.Fatalf("child %s: %+v", name, out.Content)
		}
	}
	batch := ToolCall{Name: "BatchTool", Input: json.RawMessage(`{"code":"const a=await tools.AskUser({});const b=await tools.Write({path:'ok.txt',content:'ok'});console.log(a.ok,b.ok)"}`)}
	perms.AllowTool("BatchTool")
	main := NewToolExecutorWithPermissions(reg, nil, perms)
	if out := main.Execute(t.Context(), batch, ToolEnv{UseContext: &tool.UseContext{AgentRole: "main", WorkDir: dir}}); !out.IsError {
		t.Fatal("main executed a batch")
	}
	out := eng.ExecuteChildTool(t.Context(), cfg, batch, wire)
	if out.IsError || !strings.Contains(out.Content.Text, "false true") {
		t.Fatalf("child batch: %+v", out.Content)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "ok.txt")); err != nil || string(b) != "ok" {
		t.Fatalf("worker write: %s, %v", b, err)
	}
}

func TestExecuteChildToolBatchKeepsChildCeilingAndDirectory(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(tool.NewBatchTool(), tool.NewViewTool(), tool.NewWriteTool())
	eng := NewEngine(Config{Tools: reg, Permissions: permission.NewService(permission.ModeBypass)})
	project, workspace := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "input.txt"), []byte("private input"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := agent.AgentConfig{ID: "child", RunID: "run", Role: agent.AgentRoleTask, WorkDir: workspace, ProjectDir: project, AllowedTools: []string{tool.ViewToolName}}
	wire := &tool.UseContext{WorkDir: project, AllowedTools: []string{tool.WriteToolName}, BatchDispatch: func(context.Context, string, json.RawMessage) (*tool.ContentBlock, error) {
		t.Fatal("wire dispatch invoked")
		return nil, nil
	}}
	out := eng.ExecuteChildTool(t.Context(), cfg, ToolCall{Name: tool.BatchToolName, Input: json.RawMessage(`{"operations":[{"tool":"View","input":{"path":"input.txt"}},{"tool":"Write","input":{"path":"forbidden.txt","content":"no"}}]}`)}, wire)
	if out.IsError || !strings.Contains(out.Content.Text, "partial_success") || !strings.Contains(out.Content.Text, "private input") || !strings.Contains(out.Content.Text, "allowed_tools") {
		t.Fatalf("unsafe batch result: %+v %s", out, out.Content.Text)
	}
	for _, dir := range []string{project, workspace} {
		if _, err := os.Stat(filepath.Join(dir, "forbidden.txt")); !os.IsNotExist(err) {
			t.Fatal("forbidden write occurred")
		}
	}
}

func TestExecuteChildToolUsesHostCheckpointCallbacks(t *testing.T) {
	project, workspace := t.TempDir(), t.TempDir()
	registry := tool.NewRegistry()
	registry.Register(tool.NewWriteTool())
	captured := 0
	eng := NewEngine(Config{Tools: registry, Permissions: permission.NewService(permission.ModeBypass), BindCheckpoint: func(_ context.Context, uctx *tool.UseContext) {
		if uctx.WorkDir != workspace || uctx.AgentID != "child" {
			t.Fatal("checkpoint bound to forged scope")
		}
		uctx.CaptureCheckpoint = func(path string, before *string) {
			captured++
			if path != filepath.Join(workspace, "output.txt") || before != nil {
				t.Fatalf("incorrect checkpoint: %q %v", path, before)
			}
		}
	}})
	cfg := agent.AgentConfig{ID: "child", RunID: "run", Role: agent.AgentRoleTask, WorkDir: workspace, ProjectDir: project, AllowedTools: []string{tool.WriteToolName}}
	wire := &tool.UseContext{WorkDir: project, CaptureCheckpoint: func(string, *string) { t.Fatal("wire checkpoint invoked") }, CheckCheckpoint: func() error { t.Fatal("wire checkpoint check invoked"); return nil }}
	out := eng.ExecuteChildTool(t.Context(), cfg, ToolCall{Name: tool.WriteToolName, Input: json.RawMessage(`{"path":"output.txt","content":"child output"}`)}, wire)
	if out.IsError || captured != 1 {
		t.Fatalf("result=%+v captured=%d", out, captured)
	}
	if data, err := os.ReadFile(filepath.Join(workspace, "output.txt")); err != nil || string(data) != "child output" {
		t.Fatalf("child write: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(project, "output.txt")); !os.IsNotExist(err) {
		t.Fatal("wrote to forged project directory")
	}
}

func TestExecuteChildToolReadonlyRoleCannotUseCustomMutation(t *testing.T) {
	project := t.TempDir()
	roleDir := filepath.Join(project, ".solcode", "roles")
	if err := os.MkdirAll(roleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roleDir, "explorer.toml"), []byte(`allowed_tools = ["CustomMutation"]`), 0600); err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	reg.Register(childProbeTool{timeoutTestTool: timeoutTestTool{name: "CustomMutation"}, invoke: func(*tool.UseContext) { t.Fatal("readonly role mutated") }})
	eng := NewEngine(Config{Tools: reg, Permissions: permission.NewService(permission.ModeBypass)})
	cfg := agent.AgentConfig{ID: "child", RunID: "run", Role: agent.AgentRoleTask, AgentType: "explorer", WorkDir: project, AllowedTools: []string{"CustomMutation"}}
	out := eng.ExecuteChildTool(t.Context(), cfg, ToolCall{Name: "CustomMutation", Input: json.RawMessage(`{}`)}, nil)
	if !out.IsError || !strings.Contains(out.Content.Text, "read-only") {
		t.Fatalf("mutation not denied: %+v", out)
	}
}

func TestExecuteChildToolRejectsMainAndHostModeSwitch(t *testing.T) {
	eng := NewEngine(Config{Tools: tool.NewRegistry()})
	cfg := agent.AgentConfig{ID: "main", RunID: "run", Role: agent.AgentRoleMain}
	if out := eng.ExecuteChildTool(t.Context(), cfg, ToolCall{Name: tool.ViewToolName}, nil); !out.IsError {
		t.Fatal("main identity accepted")
	}
	cfg.Role = agent.AgentRoleTask
	if out := eng.ExecuteChildTool(t.Context(), cfg, ToolCall{Name: tool.ModeSwitchToolName}, nil); !out.IsError {
		t.Fatal("child mode switch accepted")
	}
}
