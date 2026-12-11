package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/scion"
	"github.com/solosw/solcode/internal/tool"
)

func TestNativeSubagentRunnerInboxCheckpointBeforeReceipt(t *testing.T) {
	for _, failSave := range []bool{false, true} {
		t.Run(map[bool]string{false: "durable", true: "save-failure"}[failSave], func(t *testing.T) {
			cfg := workerAgent(t)
			cfg.Prompt = "inbox-test"
			message := agent.Message{ID: "mail-1", RecipientID: cfg.ID, ProjectDir: cfg.ProjectDir, TargetRunID: cfg.RunID, Text: "inbox-payload"}
			var saved, acked atomic.Bool
			runner := newTestSubagentRunner(t, func() (scion.WorkerInit, error) { return workerTestInit(), nil }, func(context.Context, agent.AgentConfig, engine.ToolCall, *tool.UseContext) engine.ToolResult {
				return engine.ToolResult{Content: tool.Result("answer")}
			}, nil, nil)
			runner.pendingMessages = func(_ context.Context, actual agent.AgentConfig) ([]agent.Message, error) {
				if actual.ID != cfg.ID || actual.RunID != cfg.RunID {
					t.Error("inbox identity mismatch")
				}
				if acked.Load() {
					return nil, nil
				}
				return []agent.Message{message}, nil
			}
			runner.ackMessages = func(_ context.Context, actual agent.AgentConfig, ids []string) error {
				if !saved.Load() {
					t.Error("receipt preceded durable checkpoint")
				}
				if actual.ID != cfg.ID || actual.RunID != cfg.RunID || len(ids) != 1 || ids[0] != message.ID {
					t.Error("receipt identity mismatch")
				}
				acked.Store(true)
				return nil
			}
			result := runner.RunSession(t.Context(), agent.SessionRequest{Config: cfg, Save: func(cp agent.Checkpoint) error {
				if cp.Stage == "agent_messages" {
					if failSave {
						return errors.New("mail storage unavailable")
					}
					found := false
					for _, m := range cp.Messages {
						for _, b := range m.Content {
							if b.OfText != nil && b.OfText.Text == message.ContextText() {
								found = true
							}
						}
					}
					if !found {
						t.Error("inbox checkpoint omitted envelope")
					}
					saved.Store(true)
				}
				return nil
			}})
			if failSave {
				if acked.Load() || !strings.Contains(result.Error, "mail storage unavailable") || !result.NoRetry {
					t.Fatalf("receipt=%v result=%+v", acked.Load(), result)
				}
			} else if result.Error != "" || !acked.Load() {
				t.Fatalf("receipt=%v result=%+v", acked.Load(), result)
			}
		})
	}
}

func TestWorkerHostControlRejectsUncheckpointedReceipt(t *testing.T) {
	cfg := workerAgent(t)
	var acks atomic.Int32
	m := agent.Message{ID: "mail-1", Text: "inbox-payload"}
	runner := &nativeSubagentRunner{pendingMessages: func(context.Context, agent.AgentConfig) ([]agent.Message, error) { return []agent.Message{m}, nil }, ackMessages: func(context.Context, agent.AgentConfig, []string) error { acks.Add(1); return nil }}
	control := newWorkerHostControl(runner, cfg)
	if _, _, err := control.handle(t.Context(), scion.WorkerFrame{Kind: "pending_messages"}); err != nil {
		t.Fatal(err)
	}
	receipt := scion.WorkerFrame{Kind: "ack_messages", MessageIDs: []string{m.ID}}
	if _, _, err := control.handle(t.Context(), receipt); err == nil || acks.Load() != 0 {
		t.Fatal("uncheckpointed receipt accepted")
	}
	control.saved(agent.Checkpoint{Snapshot: agent.Snapshot{Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(m.ContextText()))}}})
	if _, _, err := control.handle(t.Context(), receipt); err != nil || acks.Load() != 1 {
		t.Fatalf("durable receipt rejected: %v", err)
	}
}

// The fake source exercises the real process/RPC/engine path while letting the
// test control when a nested child asks a question and completes.
type workerTestEvents struct {
	mu              sync.Mutex
	wake            chan struct{}
	live, questions bool
	notifications   []string
	parked          chan struct{}
	once            sync.Once
	scope           *tool.UseContext
}

func (e *workerTestEvents) ParentEvents(u *tool.UseContext) (<-chan struct{}, bool, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.scope = u
	if e.live && !e.questions {
		e.once.Do(func() { close(e.parked) })
	}
	return e.wake, e.live, e.questions
}
func (e *workerTestEvents) DrainAgentNotifications(*tool.UseContext) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.notifications
	e.notifications = nil
	return out
}
func (e *workerTestEvents) PendingParentQuestions(context.Context, *tool.UseContext) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.questions {
		return []string{"nested-question"}
	}
	return nil
}
func (e *workerTestEvents) change(live, questions bool, notification string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.live, e.questions = live, questions
	if notification != "" {
		e.notifications = append(e.notifications, notification)
	}
	close(e.wake)
	e.wake = make(chan struct{})
}

type workerNestedClient struct{ calls int }

func (c *workerNestedClient) Create(ctx context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw := `{"id":"nested","type":"message","role":"assistant","model":"worker-test","stop_reason":"tool_use","content":[{"type":"tool_use","id":"spawn","name":"Task","input":{"action":"spawn","description":"nested child","prompt":"work"}}],"usage":{"input_tokens":1,"output_tokens":1}}`
	if c.calls > 0 {
		marker := "nested-question"
		if c.calls > 1 {
			marker = "nested-complete"
		}
		found := false
		for _, m := range req.Messages {
			for _, b := range m.Content {
				if b.OfText != nil && strings.Contains(b.OfText.Text, marker) {
					found = true
				}
			}
		}
		if !found {
			return nil, errors.New("model polled without nested child event: " + marker)
		}
		if c.calls == 1 {
			raw = `{"id":"nested","type":"message","role":"assistant","model":"worker-test","stop_reason":"tool_use","content":[{"type":"tool_use","id":"reply","name":"ReplyChild","input":{"agent_id":"grandchild","run_id":"nested-run","request_id":"question-1","answer":"use path A"}}],"usage":{"input_tokens":1,"output_tokens":1}}`
		} else {
			raw = `{"id":"nested","type":"message","role":"assistant","model":"worker-test","stop_reason":"end_turn","content":[{"type":"text","text":"nested finished"}],"usage":{"input_tokens":1,"output_tokens":1}}`
		}
	}
	c.calls++
	var message sdk.Message
	err := json.Unmarshal([]byte(raw), &message)
	return &message, err
}
func TestNativeSubagentRunnerNestedQuestionAndCompletionEvents(t *testing.T) {
	cfg := workerAgent(t)
	cfg.Prompt = "nested-events-test"
	source := &workerTestEvents{wake: make(chan struct{}), parked: make(chan struct{})}
	var models atomic.Int32
	var replied atomic.Bool
	runner := newTestSubagentRunner(t, func() (scion.WorkerInit, error) {
		init := workerTestInit()
		init.Tools = append(init.Tools, tool.ToolInfo{Name: tool.TaskToolName, Parameters: map[string]any{"type": "object"}}, tool.ToolInfo{Name: tool.ReplyChildToolName, Parameters: map[string]any{"type": "object"}})
		return init, nil
	}, func(_ context.Context, actual agent.AgentConfig, call engine.ToolCall, u *tool.UseContext) engine.ToolResult {
		if actual.ID != cfg.ID || u.RunID != cfg.RunID {
			t.Error("nested tool identity mismatch")
		}
		switch call.Name {
		case tool.TaskToolName:
			source.change(true, false, "")
			return engine.ToolResult{Content: tool.Result("submitted")}
		case tool.ReplyChildToolName:
			var reply struct {
				AgentID   string `json:"agent_id"`
				RunID     string `json:"run_id"`
				RequestID string `json:"request_id"`
			}
			if err := json.Unmarshal(call.Input, &reply); err != nil || reply.AgentID != "grandchild" || reply.RunID != "nested-run" || reply.RequestID != "question-1" {
				t.Error("nested reply lost request identity")
			}
			replied.Store(true)
			source.change(false, false, "nested-complete")
			return engine.ToolResult{Content: tool.Result("answer accepted")}
		}
		return engine.ToolResult{Content: tool.ErrorResult("unexpected nested tool"), IsError: true}
	}, nil, func(engine.Usage) { models.Add(1) })
	runner.eventSource = func() tool.AgentEventSource { return source }
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	done := make(chan agent.AgentResult, 1)
	go func() {
		done <- runner.RunSession(ctx, agent.SessionRequest{Config: cfg, Save: func(agent.Checkpoint) error { return nil }})
	}()
	select {
	case <-source.parked:
	case <-ctx.Done():
		t.Fatal("worker did not subscribe to nested child")
	}
	select {
	case result := <-done:
		t.Fatalf("worker finished before nested child event: %+v", result)
	case <-time.After(150 * time.Millisecond):
	}
	if models.Load() != 1 {
		t.Fatalf("worker polled model while child pending: %d", models.Load())
	}
	source.change(true, true, "nested-question")
	select {
	case result := <-done:
		if result.Error != "" || result.Output != "nested finished" || !replied.Load() {
			t.Fatalf("reply=%v result=%+v", replied.Load(), result)
		}
	case <-ctx.Done():
		t.Fatal("nested events did not wake worker")
	}
	source.mu.Lock()
	defer source.mu.Unlock()
	if source.scope == nil || source.scope.AgentID != string(cfg.ID) || source.scope.SessionID != string(cfg.ID) || source.scope.ProjectDir != cfg.ProjectDir {
		t.Fatalf("host event scope=%+v", source.scope)
	}
}
