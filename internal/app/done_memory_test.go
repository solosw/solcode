package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/solcode/internal/agent"
	api "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/tool"
)

func TestDoneMemorySessionSnapshot(t *testing.T) {
	a := newMemoryWriterApp(t)
	dir := a.Config.WorkDir
	current := session.NewSession("s", dir, a.Config.Model)
	ref := gomemory.MemoryRef{Partition: gomemory.Partition{Scope: a.memory.scope(dir, "s", workingLayer), Layer: workingLayer}, ID: "last_activity"}
	client := compressionClientFunc(func(ctx context.Context, r api.MessageRequest) (*sdk.Message, error) {
		r.OnThinkingDelta("hidden reasoning")
		r.OnTextDelta("password=hidden")
		saved, err := a.memory.store.Get(ctx, ref)
		if err != nil || saved.Content != "{\"ThinkingDone\":true}" {
			t.Fatalf("thinking metadata: %v %+v", err, saved)
		}
		for i := range 100 {
			r.OnThinkingDelta("hidden reasoning")
			r.OnTextDelta(strings.Repeat("visible ", 200))
			r.OnToolInputDelta(fmt.Sprint(i), fmt.Sprintf("tool%d", i), "hidden args")
		}
		return &sdk.Message{Role: "assistant", StopReason: "end_turn", Content: []sdk.ContentBlockUnion{{Type: "text", Text: "visible"}}}, nil
	})
	e := engine.NewEngine(engine.Config{Client: client, Tools: tool.NewRegistry(), Permissions: permission.NewService(permission.ModeAuto)})
	ctx := a.withDoneMemory(t.Context(), current)
	result := e.RunWithHistory(ctx, engine.RunRequest{AgentConfig: agent.AgentConfig{ID: "s", WorkDir: dir, Prompt: "start", MaxTurns: 1}, SessionID: "s"})
	if result.AgentResult.Error != "" {
		t.Fatal(result.AgentResult.Error)
	}
	saved, err := a.memory.store.Get(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot doneActivity
	var summary string
	if json.Unmarshal([]byte(saved.Content), &snapshot) != nil || !snapshot.Thinking || len(snapshot.Tools) != 8 || len(snapshot.Text) != 240 || strings.Contains(saved.Content, "hidden") {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	if saved.Version > 4 || saved.ExpiresAt == nil || itemHasForeignSource(saved, "s") {
		t.Fatalf("unexpected writes or ownership: %+v", saved)
	}
	if json.Unmarshal(saved.Attributes["summary"], &summary) != nil || len(summary) == 0 || len([]rune(summary)) > 80 || strings.Contains(summary, "visible") {
		t.Fatalf("unexpected summary: %q", summary)
	}
	candidates, err := a.retrieveGomemoryContext(ctx, "visible", current)
	if err != nil || len(candidates) != 1 || candidates[0].Content != summary || candidates[0].Source != ref.ID {
		t.Fatalf("summary index: %+v %v", candidates, err)
	}
	resultByID, err := a.ReadMemory(ctx, tool.MemoryReadRequest{SessionID: "s", WorkDir: dir, ID: ref.ID})
	if err != nil || len(resultByID.Entries) != 1 || resultByID.Entries[0].Text != saved.Content {
		t.Fatalf("lookup: %+v %v", resultByID, err)
	}
	if err := a.memory.saveDoneActivity(ctx, ref.Partition.Scope, snapshot); err != nil {
		t.Fatal(err)
	}
	same, err := a.memory.store.Get(ctx, ref)
	if err != nil || same.Version != saved.Version {
		t.Fatal("duplicate write", err)
	}
	for _, scope := range []gomemory.Scope{a.memory.scope(t.TempDir(), "s", workingLayer), a.memory.scope(dir, "other", workingLayer)} {
		ref.Partition.Scope = scope
		if _, err := a.memory.store.Get(ctx, ref); !errors.Is(err, gomemory.ErrNotFound) {
			t.Fatal("activity leaked", err)
		}
	}
	foreign := session.NewSession("s", t.TempDir(), a.Config.Model)
	if a.withDoneMemory(t.Context(), foreign) != t.Context() {
		t.Fatal("foreign project accepted")
	}
	a.Config.Memory.Enabled = false
	if a.withDoneMemory(t.Context(), current) != t.Context() {
		t.Fatal("disabled memory accepted")
	}
}
