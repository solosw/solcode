package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/hook"
	contextmessage "github.com/solosw/solcode/internal/message"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/tool"
)

func TestSessionStartMemoryStableAndObserversReceiveMetadataOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX command hook")
	}
	a := newMemoryWriterApp(t)
	dir := a.Config.WorkDir
	command := []hook.MatcherConfig{{Hooks: []hook.CommandConfig{{Command: "cat >> observations; echo >> observations"}}}}
	a.Hooks = hook.NewRuntime(hook.Config{Events: map[hook.EventName][]hook.MatcherConfig{hook.EventSessionStart: command, hook.EventBeforeModelCall: command}})
	write := func(body string) {
		t.Helper()
		if _, err := a.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: body, Kind: "preference", SessionID: "owner"}); err != nil {
			t.Fatal(err)
		}
	}
	write("stable preference")
	if err := a.SessionStart(t.Context(), "active", dir); err != nil {
		t.Fatal(err)
	}
	write("later preference")
	snapshot, err := a.sessionStartMemory(t.Context(), "active", dir)
	if err != nil || !strings.Contains(snapshot, "stable preference") || strings.Contains(snapshot, "later") {
		t.Fatalf("snapshot=%q err=%v", snapshot, err)
	}
	runner := engine.NewEngine(engine.Config{Hooks: a.Hooks, Client: compressionClientFunc(func(_ context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
		if !strings.HasSuffix(req.System, snapshot) {
			t.Fatal("missing stable suffix")
		}
		var msg sdk.Message
		err := json.Unmarshal([]byte(`{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}]}`), &msg)
		return &msg, err
	})})
	result := runner.RunWithHistory(t.Context(), engine.RunRequest{SessionID: "active", AgentConfig: agent.AgentConfig{ID: "main", Prompt: "private prompt", WorkDir: dir}, ProjectMemory: snapshot})
	if result.AgentResult.Error != "" {
		t.Fatal(result.AgentResult.Error)
	}
	observations, err := os.ReadFile(filepath.Join(dir, "observations"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(observations)), "\n")
	if len(lines) != 2 {
		t.Fatalf("events=%s", observations)
	}
	for i, want := range []hook.EventName{hook.EventSessionStart, hook.EventBeforeModelCall} {
		var event hook.Event
		if json.Unmarshal([]byte(lines[i]), &event) != nil || event.Name != want || event.SessionID != "active" || strings.Contains(lines[i], "private") || strings.Contains(lines[i], "preference") {
			t.Fatalf("event=%s", lines[i])
		}
	}
	next, err := a.sessionStartMemory(t.Context(), "next", dir)
	if err != nil || !strings.Contains(next, "later preference") {
		t.Fatalf("next=%q err=%v", next, err)
	}
	other, err := a.sessionStartMemory(t.Context(), "next", t.TempDir())
	if err != nil || other != "" {
		t.Fatalf("project leak %q, %v", other, err)
	}
}

func TestMemoryQueryUsesUserAndRecentEvidenceWithoutOverlays(t *testing.T) {
	messages := []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("actual-user-goal"))}
	for i := 0; i < 8; i++ {
		messages = append(messages, sdk.NewAssistantMessage(sdk.NewTextBlock("assistant-evidence")), sdk.NewUserMessage(sdk.NewToolResultBlock("call", "tool-error-evidence", false)))
	}
	messages = append(messages, sdk.NewUserMessage(sdk.NewTextBlock(contextmessage.DynamicContextText("memory", "excluded-memory-index"))))
	var private sdk.MessageParam
	if err := json.Unmarshal([]byte(`{"role":"assistant","content":[{"type":"thinking","thinking":"private-thinking","signature":"s"}]}`), &private); err != nil {
		t.Fatal(err)
	}
	messages = append(messages, private)
	query := memoryQueryFromMessages(messages)
	for _, want := range []string{"actual-user-goal", "assistant-evidence", "tool-error-evidence"} {
		if !strings.Contains(query, want) {
			t.Fatalf("missing %s: %s", want, query)
		}
	}
	if strings.Contains(query, "excluded-memory-index") || strings.Contains(query, "private-thinking") || len([]rune(query)) > 6000 {
		t.Fatalf("query = %s", query)
	}
}

func TestMemoryRefreshSeesWritesWithUnchangedQuery(t *testing.T) {
	a := newMemoryWriterApp(t)
	current := session.NewSession("current", a.Config.WorkDir, "chat")
	refresh := a.memoryRefresh(current)
	messages := []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("compile"))}
	first, err := refresh(t.Context(), messages)
	if err != nil || len(first) != 0 {
		t.Fatalf("first=%v err=%v", first, err)
	}
	written, err := a.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: "compile uses go build", Kind: "fact", SessionID: "current"})
	if err != nil {
		t.Fatal(err)
	}
	next, err := refresh(t.Context(), messages)
	if err != nil || len(next) != 1 || next[0].Source != written.ID {
		t.Fatalf("next=%v err=%v", next, err)
	}
}

func TestMemoryArchitectureKeepsProjectPrefixStableAndReadsBodyByID(t *testing.T) {
	a := newMemoryWriterApp(t)
	a.Config.Memory.Organizer.Enabled = false
	a.Config.MaxContextTokens = 200000
	current := session.NewSession("current", a.Config.WorkDir, "chat")
	rule, err := a.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: "Use project table-driven tests.", Kind: "rule", SessionID: "other"})
	if err != nil {
		t.Fatal(err)
	}
	body := "compile convention: " + strings.Repeat("Detailed evidence is only available through explicit memory reading. ", 20) + "BODY_END_MARKER"
	fact, err := a.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: body, Kind: "fact", SessionID: "current"})
	if err != nil {
		t.Fatal(err)
	}
	project, err := a.projectMemoryContext(t.Context(), a.Config.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	registry := tool.NewRegistry()
	registry.Register(tool.NewSearchContextTool(a))
	var systems []string
	calls := 0
	client := compressionClientFunc(func(ctx context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
		calls++
		systems = append(systems, req.System)
		if !strings.Contains(req.System, rule.Text) || strings.Contains(req.System, "BODY_END_MARKER") {
			t.Fatalf("system memory misplaced: %s", req.System)
		}
		transcript := session.Transcript(req.Messages)
		if calls == 1 {
			if !strings.Contains(transcript, fact.ID) || strings.Contains(transcript, "BODY_END_MARKER") || strings.Contains(transcript, "Detailed evidence") {
				t.Fatalf("first call must contain only candidate ID/summary: %s", transcript)
			}
			// A project rule learned mid-run must wait until the next session.
			if _, err := a.WriteMemory(ctx, tool.MemoryWriteRequest{Text: "A new convention for the next session.", Kind: "rule", SessionID: "current"}); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(map[string]any{"role": "assistant", "stop_reason": "tool_use", "content": []any{map[string]any{"type": "tool_use", "id": "read", "name": "search_context", "input": map[string]any{"source": "memory", "id": fact.ID}}}})
			var msg sdk.Message
			if err := json.Unmarshal(raw, &msg); err != nil {
				t.Fatal(err)
			}
			return &msg, nil
		}
		if !strings.Contains(transcript, "BODY_END_MARKER") {
			t.Fatal("body was not fetched by ID")
		}
		var msg sdk.Message
		if err := json.Unmarshal([]byte(`{"id":"done","type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"done"}]}`), &msg); err != nil {
			t.Fatal(err)
		}
		return &msg, nil
	})
	runner := engine.NewEngine(engine.Config{Client: client, Tools: registry, ModelName: "chat", MaxTokens: 1024, MaxContextTokens: 200000, Permissions: permission.NewService(permission.ModeBypass)})
	result := runner.RunWithHistory(t.Context(), engine.RunRequest{AgentConfig: agent.AgentConfig{ID: "current", Prompt: "compile", WorkDir: a.Config.WorkDir, MaxTurns: 3}, SessionID: "current", ProjectMemory: project, RefreshMemory: a.memoryRefresh(current)})
	if result.AgentResult.Error != "" || calls != 2 {
		t.Fatalf("calls=%d result=%+v", calls, result.AgentResult)
	}
	if systems[0] != systems[1] {
		t.Fatal("dynamic retrieval changed system prefix")
	}
	next, err := a.projectMemoryContext(t.Context(), a.Config.WorkDir)
	if err != nil || !strings.Contains(next, "A new convention") {
		t.Fatalf("next snapshot=%s err=%v", next, err)
	}
}
