package tool_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/tool"
)

func botTaskContext(t *testing.T) *tool.UseContext {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return &tool.UseContext{AgentID: "main", SessionID: "session", AgentRole: "main", WorkDir: t.TempDir(), PermissionMode: "bot", BotSwarmID: "swarm-test"}
}

func TestTaskBotWorkspaceSpawnAndResume(t *testing.T) {
	u := botTaskContext(t)
	runner := &reusableRunner{}
	c := agent.NewCoordinator(runner)
	defer c.Close()
	c.SetWorkspacePreparer(agent.NewLocalWorkspacePreparer(t.TempDir()))
	task := tool.NewTaskTool(c)
	for _, input := range []map[string]any{
		{"action": "spawn", "description": "first", "prompt": "first", "swarm": true},
		{"action": "spawn", "description": "second", "prompt": "second", "swarm": true, "workspace": "shared"},
		{"action": "spawn", "description": "ordinary", "prompt": "ordinary"},
		{"action": "run", "description": "private", "prompt": "private", "workspace": "empty"},
	} {
		requireTask(t, invokeTask(t, task, u, input))
	}
	first, second, ordinary, private := runner.configs[0], runner.configs[1], runner.configs[2], runner.configs[3]
	if first.SwarmID != u.BotSwarmID || first.WorkspaceMode != agent.WorkspaceEmpty || first.WorkDir == u.WorkDir || second.SwarmID != first.SwarmID || second.WorkDir != u.WorkDir || second.WorkspaceMode != agent.WorkspaceShared {
		t.Fatalf("wrong grouped tasks: %+v %+v", first, second)
	}
	if ordinary.SwarmID != "" || ordinary.WorkDir != u.WorkDir || ordinary.WorkspaceMode != agent.WorkspaceShared || private.SwarmID != "" || private.WorkDir == u.WorkDir || private.WorkspaceMode != agent.WorkspaceEmpty || u.SwarmID != "" || u.WorkspaceMode != "" {
		t.Fatalf("parent or ungrouped task contaminated: %+v %+v", ordinary, private)
	}
	u.BotSwarmID = "swarm-next"
	for _, action := range []string{"resume", "run"} {
		requireTask(t, invokeTask(t, task, u, map[string]any{"action": action, "agent_id": first.ID, "prompt": "continue"}))
		got := runner.configs[len(runner.configs)-1]
		if got.SwarmID != first.SwarmID || got.WorkDir != first.WorkDir || got.WorkspaceMode != first.WorkspaceMode {
			t.Fatalf("resume lost placement: %+v", got)
		}
	}
	other := *u
	other.AgentID, other.SessionID = "another-main", "another-session"
	requireTask(t, invokeTask(t, task, &other, map[string]any{"action": "resume", "agent_id": first.ID, "prompt": "continue"}))
	mailbox := map[string]any{"action": "history", "history_kind": "mailbox", "agent_id": first.ID}
	if got := invokeTask(t, task, &other, mailbox); !got.IsError {
		t.Fatalf("resume transferred swarm mailbox: %s", got.Text)
	}
	requireTask(t, invokeTask(t, task, u, mailbox))
}

func TestTaskBotWorkspaceGraph(t *testing.T) {
	u := botTaskContext(t)
	runner := &reusableRunner{}
	c := agent.NewCoordinator(runner)
	defer c.Close()
	// Capture the requested workspace before real Git creation, tested by agent.
	c.SetWorkspacePreparer(func(_ context.Context, cfg agent.AgentConfig) (agent.AgentConfig, error) { return cfg, nil })
	task := tool.NewTaskTool(c)
	requireTask(t, invokeTask(t, task, u, map[string]any{"swarm": true, "workspace": "git", "tasks": []any{
		map[string]any{"id": "a", "description": "a", "prompt": "a"},
		map[string]any{"id": "b", "description": "b", "prompt": "b", "swarm": false},
		map[string]any{"id": "c", "description": "c", "prompt": "c", "workspace": "shared", "depends_on": []string{"a", "b"}},
	}}))
	if len(runner.configs) != 3 {
		t.Fatalf("children: %d", len(runner.configs))
	}
	for _, cfg := range runner.configs {
		group, mode := u.BotSwarmID, agent.WorkspaceWorktree
		if cfg.TaskID == "b" {
			group = ""
		}
		if cfg.TaskID == "c" {
			mode = agent.WorkspaceShared
		}
		if cfg.SwarmID != group || cfg.WorkspaceMode != mode {
			t.Fatalf("wrong graph placement: %+v", cfg)
		}
	}
	props := task.InputSchema()["properties"].(map[string]any)
	item := props["tasks"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	for _, fields := range []map[string]any{props, item} {
		if fields["swarm"] == nil || fields["workspace"] == nil || fields["swarm_id"] != nil || fields["work_dir"] != nil {
			t.Fatalf("bad task properties: %v", fields)
		}
	}
}

func TestTaskBotWorkspaceInvalidOptions(t *testing.T) {
	u := botTaskContext(t)
	runner := &reusableRunner{}
	c := agent.NewCoordinator(runner)
	defer c.Close()
	task := tool.NewTaskTool(c)
	for _, tc := range []struct{ mode, role, fields string }{
		{"ultra", "main", `"swarm":false`},
		{"bot", "task", `"workspace":"empty"`},
		{"bypass", "main", `"Tasks":[{"description":"x","prompt":"x","swarm":true}]`},
		{"bot", "main", `"action":"list","swarm":true`},
		{"bot", "main", `"action":"resume","agent_id":"a","workspace":"git"`},
		{"bot", "main", `"swarm":"true"`},
		{"bot", "main", `"workspace":null`},
		{"bot", "main", `"workspace":"/tmp"`},
		{"bot", "main", `"work_dir":"/tmp"`},
		{"bot", "main", `"swarm_id":"forged"`},
		{"bot", "main", `"tasks":[{"description":"x","prompt":"x"},{"description":"y","prompt":"y","workspace":"worktree"}]`},
		{"bot", "main", `"tasks":[{"description":"x","prompt":"x","swarm_id":"forged"}]`},
	} {
		u.PermissionMode, u.AgentRole = tc.mode, tc.role
		result, err := task.Invoke(t.Context(), u, json.RawMessage(`{"description":"test","prompt":"test",`+tc.fields+"}"))
		if err != nil || result == nil || !result.IsError || len(runner.configs) != 0 {
			t.Fatalf("invalid options %+v: result=%+v err=%v", tc, result, err)
		}
	}
}

func TestTaskBotHostSwarmCannotBeOverridden(t *testing.T) {
	u := botTaskContext(t)
	u.SwarmID, u.WorkspaceMode = "explicit", agent.WorkspaceEmpty
	runner := &reusableRunner{}
	c := agent.NewCoordinator(runner)
	defer c.Close()
	c.SetWorkspacePreparer(agent.NewLocalWorkspacePreparer(t.TempDir()))
	task := tool.NewTaskTool(c)
	for _, input := range []map[string]any{{"swarm": false}, {"workspace": "shared"}} {
		input["prompt"], input["description"] = "test", "test"
		if got := invokeTask(t, task, u, input); !got.IsError {
			t.Fatalf("host scope overridden: %+v", got)
		}
	}
	requireTask(t, invokeTask(t, task, u, map[string]any{"prompt": "test", "description": "test"}))
	if got := runner.configs[0]; got.SwarmID != u.SwarmID || got.WorkspaceMode != u.WorkspaceMode || got.WorkDir == u.WorkDir {
		t.Fatalf("lost host scope: %+v", got)
	}
	u.SwarmID = "another-explicit-group"
	if got := invokeTask(t, task, u, map[string]any{"action": "resume", "agent_id": runner.configs[0].ID, "prompt": "continue"}); !got.IsError || !strings.Contains(got.Text, "outside the host") {
		t.Fatalf("cross-swarm resume: %+v", got)
	}
}

func TestTaskBotSwarmSendAndMailbox(t *testing.T) {
	u := botTaskContext(t)
	runner := &asyncGateRunner{started: make(chan agent.AgentConfig, 1), release: make(chan struct{})}
	c := agent.NewCoordinator(runner)
	defer c.Close()
	defer close(runner.release)
	c.SetWorkspacePreparer(agent.NewLocalWorkspacePreparer(t.TempDir()))
	task := tool.NewTaskTool(c)
	child := invokeTaskRaw(t, task, u, map[string]any{"action": "spawn", "prompt": "test", "description": "test", "swarm": true, "workspace": "shared"})
	requireTask(t, child)
	for _, input := range []map[string]any{
		{"action": "send", "agent_id": child.AgentID, "message": "hello child"},
		{"action": "history", "agent_id": child.AgentID, "history_kind": "mailbox"},
	} {
		got := invokeTaskRaw(t, task, u, input)
		requireTask(t, got)
		if !strings.Contains(got.Text, "hello child") || !strings.Contains(got.Text, u.BotSwarmID) {
			t.Fatal(got.Text)
		}
		other := *u
		other.SessionID = "unrelated-session"
		if got := invokeTaskRaw(t, task, &other, input); !got.IsError {
			t.Fatalf("foreign group accepted: %+v", got)
		}
	}
}
