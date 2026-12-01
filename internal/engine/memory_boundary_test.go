package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
)

func TestMemoryRefreshAtModelBoundariesKeepsSystemStable(t *testing.T) {
	registry, dir := dynamicTestRegistry(t)
	var requests []cpanthropic.MessageRequest
	refreshes := 0
	client := backgroundTestClient(func(_ context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
		requests = append(requests, req)
		if refreshes != len(requests) {
			t.Fatalf("refreshes=%d requests=%d", refreshes, len(requests))
		}
		if !strings.HasSuffix(req.System, "# Project memory\n\nAlways use project formatting.") {
			t.Fatal("project memory missing from stable system suffix")
		}
		if messagesContain(req.Messages, "Always use project formatting.") || messagesContain(req.Messages, "private full memory body") {
			t.Fatal("project memory or unrequested body leaked into dynamic messages")
		}
		if len(requests) > 1 {
			if requests[0].System != req.System {
				t.Fatal("candidate refresh changed system prefix")
			}
			requireMessagePrefix(t, requests[len(requests)-2].Messages, req.Messages)
		}
		switch len(requests) {
		case 1, 2:
			return backgroundMessage(t, dynamicReadCall("read"+string(rune(48+len(requests))), 0)), nil
		default:
			return backgroundMessage(t), nil
		}
	})
	eng := NewEngine(Config{Client: client, Tools: registry, MaxTurns: 4})
	result := eng.RunWithHistory(t.Context(), RunRequest{
		AgentConfig:   agent.AgentConfig{ID: "main", Prompt: "read a.go", WorkDir: dir},
		ProjectMemory: "Always use project formatting.",
		RefreshMemory: func(_ context.Context, messages []sdk.MessageParam) ([]ContextItem, error) {
			refreshes++
			if refreshes == 1 {
				if !messagesContain(messages, "read a.go") {
					t.Fatal("first refresh did not see user prompt")
				}
			} else if len(backgroundResultTexts(messages, "read"+string(rune(47+refreshes)))) != 1 {
				t.Fatal("refresh did not see latest tool result")
			}
			if refreshes == 3 {
				return nil, nil
			}
			return []ContextItem{{Title: "memory-" + string(rune(48+refreshes)), Content: "Short candidate overview; use ReadMemory for details."}}, nil
		},
	})
	if result.AgentResult.Error != "" || refreshes != 3 || len(requests) != 3 {
		t.Fatalf("error=%q refreshes=%d requests=%d", result.AgentResult.Error, refreshes, len(requests))
	}
	if !messagesContain(requests[0].Messages, "memory-1") || !messagesContain(requests[1].Messages, "memory-2") {
		t.Fatal("candidate index did not update")
	}
	if !messagesContain(requests[2].Messages, dynamicContextClears["memory"]) {
		t.Fatal("empty refresh did not clear old candidates")
	}
}

func TestMemoryRefreshErrorStopsBeforeModel(t *testing.T) {
	calls := 0
	eng := NewEngine(Config{Client: backgroundTestClient(func(context.Context, cpanthropic.MessageRequest) (*sdk.Message, error) {
		calls++
		return backgroundMessage(t), nil
	})})
	result := eng.RunWithHistory(t.Context(), RunRequest{AgentConfig: agent.AgentConfig{ID: "main", Prompt: "task", WorkDir: t.TempDir()}, RefreshMemory: func(context.Context, []sdk.MessageParam) ([]ContextItem, error) {
		return nil, errors.New("memory unavailable")
	}})
	if calls != 0 || !result.AgentResult.NoRetry || !strings.Contains(result.AgentResult.Error, "memory unavailable") {
		t.Fatalf("calls=%d result=%+v", calls, result.AgentResult)
	}
}

func TestDynamicMemoryClearSurvivesResume(t *testing.T) {
	d := newDynamicContext(nil)
	messages := d.append(nil, ContextBuilder{}, RunRequest{MemoryContext: []ContextItem{{Content: "candidate index"}}}, false)
	cleared := d.append(messages, ContextBuilder{}, RunRequest{}, false)
	if len(cleared) != len(messages)+1 || !messagesContain(cleared[len(messages):], dynamicContextClears["memory"]) {
		t.Fatal("missing memory reset")
	}
	if got := newDynamicContext(cleared).append(cleared, ContextBuilder{}, RunRequest{}, false); len(got) != len(cleared) {
		t.Fatal("memory reset repeated after resume")
	}
}
