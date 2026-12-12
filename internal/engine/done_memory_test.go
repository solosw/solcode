package engine

import (
	"strings"
	"testing"

	"github.com/solosw/solcode/internal/agent"
	api "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/hook"
)

func TestDoneMemoryPublicBlocksOnly(t *testing.T) {
	dir := t.TempDir()
	var got []DoneBlock
	ctx := WithDoneMemory(t.Context(), "s", dir, func(b DoneBlock) { got = append(got, b) })
	req := RunRequest{SessionID: "s", AgentConfig: agent.AgentConfig{WorkDir: dir}}
	l := newLifecycle(ctx, nil, req)
	var stream api.MessageRequest
	l.bind(&stream)
	stream.OnTextDelta("hello")
	stream.OnTextDelta(" world")
	stream.OnThinkingDelta("private")
	stream.OnToolInputDelta("a", "View", "private input")
	l.response(backgroundMessage(t, backgroundCall("a", "View", nil)))
	l.toolDone("View", "private result", true, "a")
	l.toolDone("View", "duplicate", false, "a")
	l.response(backgroundMessage(t))
	l.delta(false, strings.Repeat("a", 8192))
	l.finish(RunResult{}, true)
	if len(got) != 6 || got[0] != (DoneBlock{Name: hook.EventTextDone, Text: "hello world"}) || got[1] != (DoneBlock{Name: hook.EventThinkingDone}) || got[2] != (DoneBlock{Name: hook.EventToolDone, Tool: "View", Failed: true}) || got[3].Text != "all done" || len(got[4].Text) > 1024 || got[5].Name != hook.EventDone {
		t.Fatalf("blocks: %+v", got)
	}
	for _, other := range []RunRequest{{SessionID: "s", AgentConfig: agent.AgentConfig{WorkDir: dir, Role: agent.AgentRoleTask}}, {SessionID: "s", AgentConfig: agent.AgentConfig{WorkDir: t.TempDir()}}, {SessionID: "other", AgentConfig: req.AgentConfig}, {SessionID: "s", AgentConfig: req.AgentConfig, CompactOnly: true}} {
		if newLifecycle(ctx, nil, other).memory != nil {
			t.Fatal("foreign lifecycle received memory writer")
		}
	}
}
