package engine

import (
	"context"
	"errors"
	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/tool"
	"strings"
	"testing"
	"time"
)

func TestAgentInboxCheckpointBeforeReceiptAndResumeDeduplication(t *testing.T) {
	m := agent.Message{ID: "message-one", SenderID: "sibling", RecipientID: "child", Text: "keep this interface", CreatedAt: time.Now()}
	cfg := agent.AgentConfig{ID: "child", RunID: "run", Role: agent.AgentRoleTask}
	for _, failSave := range []bool{true, false} {
		t.Run(map[bool]string{true: "checkpoint failure", false: "receipt crash"}[failSave], func(t *testing.T) {
			saved := false
			acknowledgements := 0
			messages := []sdk.MessageParam{}
			req := RunRequest{AgentConfig: cfg, Checkpoint: func(cp agent.Checkpoint) error {
				if failSave {
					return errors.New("disk unavailable")
				}
				saved = true
				if cp.Stage != "agent_messages" {
					t.Fatal(cp.Stage)
				}
				return nil
			}}
			eng := NewEngine(Config{PendingAgentMessages: func(context.Context, agent.AgentConfig) ([]agent.Message, error) { return []agent.Message{m}, nil }, AckAgentMessages: func(context.Context, agent.AgentConfig, []string) error {
				acknowledgements++
				if !saved {
					t.Fatal("ack before durable checkpoint")
				}
				return errors.New("receipt connection lost")
			}})
			_, err := eng.receiveAgentMessages(t.Context(), cfg, &req, &messages, nil, agent.TokenUsage{})
			if err == nil {
				t.Fatal("injected failure ignored")
			}
			if failSave {
				if acknowledgements != 0 {
					t.Fatal("acknowledged unsaved message")
				}
				return
			}
			// The checkpoint was durable, but the receipt failed. A restored worker must
			// recognize that exact envelope and acknowledge without duplicating context.
			eng.config.AckAgentMessages = func(context.Context, agent.AgentConfig, []string) error { return nil }
			added, err := eng.receiveAgentMessages(t.Context(), cfg, &req, &messages, nil, agent.TokenUsage{})
			if err != nil || added != 0 || len(messages) != 1 {
				t.Fatalf("duplicate restored inbox: added=%d len=%d err=%v", added, len(messages), err)
			}
		})
	}
}

func TestAgentInboxRunningRecipientQueuesUntilModelBoundary(t *testing.T) {
	first := agent.Message{ID: "before-call", SenderID: "sibling", RecipientID: "main", RecipientMain: true, Text: "first message", CreatedAt: time.Now()}
	second := agent.Message{ID: "during-call", SenderID: "sibling", RecipientID: "main", RecipientMain: true, Text: "busy recipient message", CreatedAt: time.Now().Add(time.Millisecond)}
	pending := []agent.Message{first}
	saved := map[string]bool{}
	acks := 0
	modelCalls := 0
	client := &persistentClient{respond: func(index int, req cpanthropic.MessageRequest) (*sdk.Message, error) {
		modelCalls++
		serialized := legacyHistoryPrompt(req.Messages)
		if index == 0 {
			if !strings.Contains(serialized, first.Text) || strings.Contains(serialized, second.Text) {
				t.Fatal("incorrect initial inbox")
			}
			pending = append(pending, second)
		} else if index == 1 {
			if !strings.Contains(serialized, second.Text) {
				t.Fatal("busy message was not queued to next boundary")
			}
		} else {
			t.Fatalf("extra model polling call %d", index)
		}
		return backgroundMessage(t), nil
	}}
	eng := NewEngine(Config{Client: client, ModelName: "chat", Tools: tool.NewRegistry(), MaxTurns: 4, PendingAgentMessages: func(_ context.Context, cfg agent.AgentConfig) ([]agent.Message, error) {
		if cfg.ParentSessionID != "main-session" {
			t.Fatal("main session mapping lost")
		}
		return pending, nil
	}, AckAgentMessages: func(_ context.Context, _ agent.AgentConfig, ids []string) error {
		for _, id := range ids {
			if !saved[id] {
				t.Fatalf("receipt before checkpoint for %s", id)
			}
			acks++
		}
		pending = nil
		return nil
	}})
	result := eng.RunWithHistory(t.Context(), RunRequest{AgentConfig: agent.AgentConfig{ID: "main", Role: agent.AgentRoleMain, WorkDir: t.TempDir(), Prompt: "continue"}, SessionID: "main-session", Checkpoint: func(cp agent.Checkpoint) error {
		if cp.Stage == "agent_messages" {
			text := legacyHistoryPrompt(cp.Messages)
			for _, m := range []agent.Message{first, second} {
				if strings.Contains(text, m.ContextText()) {
					saved[m.ID] = true
				}
			}
		}
		return nil
	}})
	if result.AgentResult.Error != "" || modelCalls != 2 || acks != 2 {
		t.Fatalf("result=%+v calls=%d acks=%d", result.AgentResult, modelCalls, acks)
	}
}

func TestAgentInboxRequiresDurableCheckpoint(t *testing.T) {
	acknowledged := false
	eng := NewEngine(Config{PendingAgentMessages: func(context.Context, agent.AgentConfig) ([]agent.Message, error) {
		return []agent.Message{{ID: "queued", Text: "keep me"}}, nil
	}, AckAgentMessages: func(context.Context, agent.AgentConfig, []string) error { acknowledged = true; return nil }})
	messages := []sdk.MessageParam{}
	if _, err := eng.receiveAgentMessages(t.Context(), agent.AgentConfig{}, &RunRequest{}, &messages, nil, agent.TokenUsage{}); err == nil || acknowledged || len(messages) != 0 {
		t.Fatal("unsaved message was consumed")
	}
}

func TestAgentInboxAtFinalTurnStaysQueuedForIdleContinuation(t *testing.T) {
	var pending []agent.Message
	acks := 0
	client := &persistentClient{respond: func(int, cpanthropic.MessageRequest) (*sdk.Message, error) {
		pending = []agent.Message{{ID: "late", Text: "continue after current run", CreatedAt: time.Now()}}
		return backgroundMessage(t), nil
	}}
	eng := NewEngine(Config{Client: client, ModelName: "chat", Tools: tool.NewRegistry(), MaxTurns: 1, PendingAgentMessages: func(context.Context, agent.AgentConfig) ([]agent.Message, error) { return pending, nil }, AckAgentMessages: func(context.Context, agent.AgentConfig, []string) error { acks++; pending = nil; return nil }})
	result := eng.RunWithHistory(t.Context(), RunRequest{AgentConfig: agent.AgentConfig{ID: "child", Role: agent.AgentRoleTask, WorkDir: t.TempDir(), Prompt: "original task"}, Checkpoint: func(agent.Checkpoint) error { return nil }})
	if result.AgentResult.Error != "" || len(pending) != 1 || acks != 0 {
		t.Fatalf("message consumed without model capacity: %+v pending=%d acks=%d", result.AgentResult, len(pending), acks)
	}
}
