package engine

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/agentsession"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

type nestedChildStart struct {
	config  agent.AgentConfig
	history int
}

type nestedChildRunner struct {
	started chan nestedChildStart
	engine  *Engine
}

func (r *nestedChildRunner) Run(ctx context.Context, cfg agent.AgentConfig) agent.AgentResult {
	return r.RunSession(ctx, agent.SessionRequest{Config: cfg})
}

func (r *nestedChildRunner) RunSession(ctx context.Context, req agent.SessionRequest) agent.AgentResult {
	cfg := req.Config
	r.started <- nestedChildStart{cfg, len(req.Snapshot.Messages)}
	if cfg.ID == "parent" {
		<-ctx.Done()
		return agent.AgentResult{Error: ctx.Err().Error(), NoRetry: true}
	}
	output := "finished " + cfg.Prompt
	if cfg.Prompt == "question" {
		req.Snapshot.Messages = append(req.Snapshot.Messages, sdk.NewAssistantMessage(sdk.NewToolUseBlock("question-call", map[string]any{"question": "Which version?"}, tool.AskParentToolName)))
		if err := req.Save(agent.Checkpoint{Snapshot: req.Snapshot, Stage: "response"}); err != nil {
			return agent.AgentResult{Error: err.Error(), NoRetry: true}
		}
		result := r.engine.ExecuteChildTool(ctx, cfg, ToolCall{Name: tool.AskParentToolName, Input: json.RawMessage(`{"question":"Which version?"}`)}, &tool.UseContext{MessageID: "question-call"})
		if result.IsError {
			return agent.AgentResult{Error: result.Content.Text, NoRetry: true}
		}
		output = result.Content.Text
		req.Snapshot.Messages = append(req.Snapshot.Messages, sdk.NewUserMessage(sdk.NewToolResultBlock("question-call", output, false)))
	}
	if req.Save != nil {
		snapshot := req.Snapshot
		snapshot.Messages = append(snapshot.Messages, sdk.NewUserMessage(sdk.NewTextBlock(cfg.Prompt)), sdk.NewAssistantMessage(sdk.NewTextBlock(output)))
		if err := req.Save(agent.Checkpoint{Snapshot: snapshot, Stage: "completed"}); err != nil {
			return agent.AgentResult{Error: err.Error(), NoRetry: true}
		}
	}
	return agent.AgentResult{Output: output}
}

func TestExecuteChildToolNestedTaskLifecycleAndWorkspace(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, mode := range []agent.WorkspaceMode{agent.WorkspaceShared, agent.WorkspaceEmpty, agent.WorkspaceWorktree} {
		t.Run(string(mode), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			project := t.TempDir()
			roleDir := filepath.Join(project, ".solcode", "roles")
			if err := os.MkdirAll(roleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(roleDir, "worker.toml"), []byte(`instructions = "project worker"
allowed_tools = ["Task", "Subagent", "View"]`), 0600); err != nil {
				t.Fatal(err)
			}
			if mode == agent.WorkspaceWorktree {
				if _, err := exec.LookPath("git"); err != nil {
					t.Skip("Git not installed")
				}
				for _, args := range [][]string{{"init"}, {"add", ".solcode"}, {"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "initial"}} {
					if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", project}, args...)...).CombinedOutput(); err != nil {
						t.Fatalf("git: %s %v", out, err)
					}
				}
			}
			runner := &nestedChildRunner{started: make(chan nestedChildStart, 12)}
			c := agent.NewCoordinator(runner, agentsession.NewFileStore(t.TempDir()))
			defer c.Close()
			c.SetWorkspacePreparer(agent.NewLocalWorkspacePreparer(t.TempDir()))
			registry := tool.NewRegistry()
			registry.Register(tool.NewTaskTool(c), tool.NewSubagentTool(c), tool.NewAskParentTool(c), tool.NewReplyChildTool(c), tool.NewViewTool(), tool.NewWriteTool())
			permissions := permission.NewServiceWithConfig(permission.Config{Mode: permission.ModeBypass, BypassSubagents: true})
			eng := NewEngine(Config{Tools: registry, Permissions: permissions})
			runner.engine = eng
			parent := agent.AgentConfig{ID: "parent", RunID: "parent-run", ParentID: "main", ParentSessionID: "main-session", Role: agent.AgentRoleTask, AgentType: "worker", WorkDir: project, ForkContext: "none", Prompt: "parent", AllowedTools: []string{tool.TaskToolName, tool.SubagentToolName, tool.ViewToolName}}
			spawnCtx := ctx
			if mode != agent.WorkspaceShared {
				spawnCtx = agent.WithSwarm(ctx, agent.SwarmContext{ID: "group", ProjectDir: project, WorkspaceMode: mode})
			}
			if _, err := c.Spawn(spawnCtx, parent); err != nil {
				t.Fatal(err)
			}
			select {
			case start := <-runner.started:
				parent = start.config
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			call := func(name string, input any) *tool.ContentBlock {
				t.Helper()
				raw, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				// Worker-supplied ownership, workspace and mode must never steer nesting.
				result := eng.ExecuteChildTool(ctx, parent, ToolCall{Name: name, Input: raw}, &tool.UseContext{AgentID: "main", AgentRole: "main", SessionID: "forged", WorkDir: t.TempDir(), ProjectDir: t.TempDir(), SwarmID: "forged", PermissionMode: "ultra", AllowedTools: []string{tool.WriteToolName}})
				if result.IsError || result.Content == nil || result.Content.IsError {
					t.Fatalf("%s: %+v", name, result.Content)
				}
				return result.Content
			}
			next := func() nestedChildStart {
				t.Helper()
				select {
				case start := <-runner.started:
					return start
				case <-ctx.Done():
					t.Fatal(ctx.Err())
					return nestedChildStart{}
				}
			}
			receipt := call(tool.TaskToolName, map[string]any{"action": "spawn", "description": "nested", "prompt": "first", "fork_context": "none", "allowed_tools": []string{tool.ViewToolName, tool.WriteToolName}})
			child := next().config
			if child.ParentID != parent.ID || child.ParentSessionID != string(parent.ID) || child.ProjectWorkDir() != project || child.SwarmID != parent.SwarmID || child.WorkspaceMode != mode || child.RoleInstructions != "project worker" || !slices.Equal(child.AllowedTools, []string{tool.ViewToolName}) {
				t.Fatalf("nested authority/workspace: %+v", child)
			}
			if mode == agent.WorkspaceShared && child.WorkDir != project {
				t.Fatalf("shared cwd: %q", child.WorkDir)
			}
			if mode != agent.WorkspaceShared && (child.WorkDir == parent.WorkDir || child.WorkDir == project) {
				t.Fatalf("nested workspace reused: %+v", child)
			}
			call(tool.TaskToolName, map[string]any{"action": "wait", "agent_id": receipt.AgentID, "run_id": receipt.RunID, "timeout_ms": 2000})
			resumed := call(tool.TaskToolName, map[string]any{"action": "resume", "agent_id": receipt.AgentID, "prompt": "second"})
			start := next()
			if resumed.RunID == receipt.RunID || start.config.WorkDir != child.WorkDir || start.history != 2 || !slices.Equal(start.config.AllowedTools, child.AllowedTools) {
				t.Fatalf("resume lost history/workspace/ceiling: %+v", start)
			}
			call(tool.TaskToolName, map[string]any{"action": "wait", "agent_id": resumed.AgentID, "run_id": resumed.RunID, "timeout_ms": 2000})
			for _, name := range []string{tool.TaskToolName, tool.SubagentToolName} {
				result := call(name, map[string]any{"action": "run", "description": "synchronous nested", "prompt": "sync", "fork_context": "none"})
				if !strings.Contains(result.Text, "finished sync") {
					t.Fatal(result.Text)
				}
				next()
			}
			question := call(tool.TaskToolName, map[string]any{"action": "spawn", "description": "question", "prompt": "question", "fork_context": "none"})
			next()
			scope := agent.Scope{ParentID: parent.ID, ParentSessionID: string(parent.ID), WorkDir: project}
			var questions []agent.ParentRequest
			for len(questions) == 0 {
				changed, _, _ := c.ParentActivity(scope)
				var err error
				questions, err = c.ParentQuestions(ctx, scope)
				if err != nil {
					t.Fatal(err)
				}
				if len(questions) == 0 {
					select {
					case <-changed:
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
			}
			result := call(tool.TaskToolName, map[string]any{"action": "questions"})
			if !strings.Contains(result.Text, "Which version?") {
				t.Fatal(result.Text)
			}
			q := questions[0]
			call(tool.ReplyChildToolName, map[string]any{"agent_id": q.AgentID, "run_id": q.RunID, "request_id": q.ID, "answer": "v2"})
			answer := call(tool.TaskToolName, map[string]any{"action": "wait", "agent_id": question.AgentID, "run_id": question.RunID, "timeout_ms": 2000})
			if !strings.Contains(answer.Text, "v2") {
				t.Fatal(answer.Text)
			}
			// A mode change and a narrowed parent ceiling apply to the very next call.
			permissions.SetMode(permission.ModePlan)
			denied := eng.ExecuteChildTool(ctx, parent, ToolCall{Name: tool.TaskToolName, Input: json.RawMessage(`{"action":"spawn","description":"blocked","prompt":"blocked"}`)}, nil)
			if !denied.IsError {
				t.Fatal("nested delegation bypassed live plan mode")
			}
			permissions.SetMode(permission.ModeBypass)
			permissions.SetBypassSubagents(false)
			denied = eng.ExecuteChildTool(ctx, parent, ToolCall{Name: tool.TaskToolName, Input: json.RawMessage(`{"action":"spawn","description":"blocked","prompt":"blocked"}`)}, nil)
			if !denied.IsError {
				t.Fatal("nested delegation bypassed disabled subagents")
			}
			permissions.SetBypassSubagents(true)
			parent.AllowedTools = []string{tool.ViewToolName}
			denied = eng.ExecuteChildTool(ctx, parent, ToolCall{Name: tool.TaskToolName, Input: json.RawMessage(`{"action":"spawn","description":"blocked","prompt":"blocked"}`)}, nil)
			if !denied.IsError {
				t.Fatal("nested delegation bypassed parent tool ceiling")
			}
		})
	}
}

func TestExecuteChildToolPreservesValidatedSkillRootOrder(t *testing.T) {
	project, first, active := t.TempDir(), t.TempDir(), t.TempDir()
	for root, text := range map[string]string{first: "first skill", active: "active skill"} {
		if err := os.MkdirAll(filepath.Join(root, "references"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "references", "shared.md"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	registry := tool.NewRegistry()
	registry.Register(tool.NewViewTool(), tool.NewBatchTool())
	eng := NewEngine(Config{Tools: registry, SkillRoots: []string{first, active}, Permissions: permission.NewService(permission.ModeBypass)})
	cfg := agent.AgentConfig{ID: "child", RunID: "run", Role: agent.AgentRoleTask, WorkDir: project, AllowedTools: []string{tool.ViewToolName}}
	for _, tc := range []struct {
		name  string
		input json.RawMessage
	}{
		{tool.ViewToolName, json.RawMessage(`{"path":"references/shared.md"}`)},
		{tool.BatchToolName, json.RawMessage(`{"operations":[{"tool":"View","input":{"path":"references/shared.md"}}]}`)},
	} {
		out := eng.ExecuteChildTool(t.Context(), cfg, ToolCall{Name: tc.name, Input: tc.input}, &tool.UseContext{SkillRoots: []string{active, first}})
		if out.IsError || !strings.Contains(out.Content.Text, "active skill") || strings.Contains(out.Content.Text, "first skill") {
			t.Fatalf("lost active skill order: %+v", out.Content)
		}
	}
	out := eng.ExecuteChildTool(t.Context(), cfg, ToolCall{Name: tool.ViewToolName, Input: json.RawMessage(`{"path":"references/shared.md"}`)}, &tool.UseContext{SkillRoots: []string{active, t.TempDir()}})
	if !out.IsError || !strings.Contains(out.Content.Text, "unknown skill root") {
		t.Fatalf("unknown root accepted: %+v", out.Content)
	}
	if !slices.Equal(eng.config.SkillRoots, []string{first, active}) {
		t.Fatal("worker reordered host roots")
	}
}
