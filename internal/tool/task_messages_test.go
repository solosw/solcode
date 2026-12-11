package tool_test

import (
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/tool"
	"strings"
	"testing"
)

func TestTaskSendUsesAuthenticatedChildIdentityAndMailboxHistory(t *testing.T) {
	project := t.TempDir()
	runner := &asyncGateRunner{started: make(chan agent.AgentConfig, 2), release: make(chan struct{})}
	c := agent.NewCoordinator(runner)
	defer c.Close()
	cfgs := []agent.AgentConfig{{ID: "child-a", RunID: "run-a", ParentID: "main", ParentSessionID: "owner-session", Role: agent.AgentRoleTask, WorkDir: project, ForkContext: "none", Prompt: "a"}, {ID: "child-b", RunID: "run-b", ParentID: "main", ParentSessionID: "owner-session", Role: agent.AgentRoleTask, WorkDir: project, ForkContext: "none", Prompt: "b"}}
	for _, cfg := range cfgs {
		if _, err := c.Spawn(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
	}
	task := tool.NewTaskTool(c)
	child := &tool.UseContext{AgentID: "child-a", RunID: "run-a", SessionID: "child-a", AgentRole: "task", WorkDir: project, PermissionMode: "bypass"}
	request := map[string]any{"action": "send", "agent_id": "child-b", "message_id": "once", "message": "use v2", "sender_id": "main", "sender_run_id": "forged"}
	result := invokeTaskRaw(t, task, child, request)
	requireTask(t, result)
	if !strings.Contains(result.Text, `"accepted":true`) || !strings.Contains(result.Text, `"task_complete":false`) || !strings.Contains(result.Text, `"sender_id":"child-a"`) || strings.Contains(result.Text, "forged") {
		t.Fatalf("unsafe send receipt: %s", result.Text)
	}
	requireTask(t, invokeTaskRaw(t, task, child, request))
	pending, err := c.PendingMessages(t.Context(), "child-b", "run-b")
	if err != nil || len(pending) != 1 {
		t.Fatalf("duplicate messages: %+v %v", pending, err)
	}
	history := invokeTaskRaw(t, task, child, map[string]any{"action": "history", "history_kind": "mailbox"})
	requireTask(t, history)
	if !strings.Contains(history.Text, "use v2") {
		t.Fatal(history.Text)
	}
	parent := invokeTaskRaw(t, task, child, map[string]any{"action": "send", "agent_id": "parent", "message": "implementation ready"})
	requireTask(t, parent)
	if !strings.Contains(parent.Text, `"recipient_session_id":"owner-session"`) {
		t.Fatal(parent.Text)
	}
}
