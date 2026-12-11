package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/scion"
	"github.com/solosw/solcode/internal/tool"
)

type workerCoordinatorClient struct{ calls int }

func (c *workerCoordinatorClient) Create(ctx context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, input, id := tool.TaskToolName, any(map[string]any{"action": "spawn", "description": "nested child", "prompt": "work"}), "spawn"
	if c.calls == 1 {
		var question agent.ParentRequest
		found := false
		for _, m := range req.Messages {
			for _, b := range m.Content {
				if b.OfText == nil || !strings.Contains(b.OfText.Text, "status: needs_input") {
					continue
				}
				text := b.OfText.Text
				start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
				if start >= 0 && end > start && json.Unmarshal([]byte(text[start:end+1]), &question) == nil {
					found = true
				}
			}
		}
		if !found {
			return nil, errors.New("parent model called without real child question")
		}
		name, input, id = tool.ReplyChildToolName, tool.ReplyChildParams{AgentID: string(question.AgentID), RunID: question.RunID, RequestID: question.ID, Answer: "use path A"}, "reply"
	} else if c.calls > 1 {
		found := false
		for _, m := range req.Messages {
			for _, b := range m.Content {
				if b.OfText != nil && strings.Contains(b.OfText.Text, "The subagent run has finished") && strings.Contains(b.OfText.Text, "worker complete") {
					found = true
				}
			}
		}
		if !found {
			return nil, errors.New("parent model polled before real child completion")
		}
		var message sdk.Message
		err := json.Unmarshal([]byte(`{"id":"nested","type":"message","role":"assistant","model":"worker-test","stop_reason":"end_turn","content":[{"type":"text","text":"coordinator nested finished"}],"usage":{"input_tokens":1,"output_tokens":1}}`), &message)
		c.calls++
		return &message, err
	}
	body, err := json.Marshal(map[string]any{"id": "nested", "type": "message", "role": "assistant", "model": "worker-test", "stop_reason": "tool_use", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
	if err != nil {
		return nil, err
	}
	var message sdk.Message
	err = json.Unmarshal(body, &message)
	c.calls++
	return &message, err
}

func TestNativeSubagentRunnerCoordinatorNestedAskParent(t *testing.T) {
	cfg := workerAgent(t)
	cfg.Prompt = "coordinator-nested-test"
	var host *engine.Engine
	var asks, replies, spawns atomic.Int32
	runner := newTestSubagentRunner(t, func() (scion.WorkerInit, error) {
		init := workerTestInit()
		init.Tools = append(init.Tools, tool.ToolInfo{Name: tool.TaskToolName, Parameters: map[string]any{"type": "object"}}, tool.ToolInfo{Name: tool.ReplyChildToolName, Parameters: map[string]any{"type": "object"}})
		return init, nil
	}, func(ctx context.Context, actual agent.AgentConfig, call engine.ToolCall, u *tool.UseContext) engine.ToolResult {
		switch call.Name {
		case tool.TaskToolName:
			spawns.Add(1)
		case tool.AskParentToolName:
			asks.Add(1)
		case tool.ReplyChildToolName:
			replies.Add(1)
		}
		result := host.ExecuteChildTool(ctx, actual, call, u)
		if result.IsError {
			t.Errorf("nested host tool %s failed: %s", call.Name, result.Content.Text)
		}
		return result
	}, nil, nil)
	coordinator := agent.NewCoordinator(runner)
	t.Cleanup(coordinator.Close)
	task := tool.NewTaskTool(coordinator)
	registry := tool.NewRegistry()
	registry.Register(task, tool.NewAskParentTool(coordinator), tool.NewReplyChildTool(coordinator))
	permissions := permission.NewService(permission.ModeBypass)
	permissions.SetBypassSubagents(true)
	host = engine.NewEngine(engine.Config{Tools: registry, Permissions: permissions, ModelName: cfg.Model})
	source := task.(tool.AgentEventSource)
	runner.eventSource = func() tool.AgentEventSource { return source }
	runner.pendingMessages = func(ctx context.Context, cfg agent.AgentConfig) ([]agent.Message, error) {
		return coordinator.PendingMessages(ctx, cfg.ID, cfg.RunID)
	}
	runner.ackMessages = func(ctx context.Context, cfg agent.AgentConfig, ids []string) error {
		return coordinator.AckMessages(ctx, cfg.ID, cfg.RunID, ids)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	if _, err := coordinator.Spawn(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	result, err := coordinator.Wait(ctx, cfg.ID)
	if err != nil || result.Error != "" || result.Output != "coordinator nested finished" {
		t.Fatalf("result=%+v err=%v asks=%d replies=%d", result, err, asks.Load(), replies.Load())
	}
	records, err := coordinator.Records(ctx, agent.Scope{WorkDir: cfg.ProjectDir})
	if err != nil || len(records) != 2 {
		t.Fatalf("expected parent and nested child, got %d records: %v", len(records), err)
	}
	for _, record := range records {
		if record.Status.ID != cfg.ID && (record.Status.ParentID != cfg.ID || record.Status.State != agent.AgentIdle || record.Result.Output != "worker complete") {
			t.Fatalf("unexpected nested child: status=%+v result=%+v", record.Status, record.Result)
		}
	}
	if asks.Load() != 1 || replies.Load() != 1 || spawns.Load() != 1 {
		t.Fatalf("replayed nested work: asks=%d replies=%d spawns=%d", asks.Load(), replies.Load(), spawns.Load())
	}
}
