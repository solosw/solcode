package engine

import (
	"context"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/hook"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

func TestPTCPublicBuiltinsAndImageResult(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "pixel.png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	calls, builtinCalls, starts, finished := 0, 0, 0, 0
	registry := tool.NewRegistry()
	registry.Register(tool.NewBatchToolWithPTC(tool.DefaultBatchLimits, true), tool.NewViewTool(), &backgroundTestTool{name: tool.DiffToolName, run: func(context.Context) *tool.ContentBlock {
		builtinCalls++
		return tool.Result("extra builtin ran")
	}})
	client := backgroundTestClient(func(_ context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
		calls++
		if calls == 1 {
			return backgroundMessage(t, backgroundCall("program", tool.BatchToolName, map[string]any{"code": `const d=await tools.Diff({}); if(!d.ok) throw Error(d.error||d.content); const a=await tools.View({path:"pixel.png"}); const b=await tools.View({path:"pixel.png"}); if(!a.ok||!b.ok||!a.image_attached||!b.image_attached) throw Error(a.content||a.error); console.log(d.content,a.content);`})), nil
		}
		images := 0
		for _, message := range req.Messages {
			for _, block := range message.Content {
				if block.OfToolResult == nil || block.OfToolResult.ToolUseID != "program" {
					continue
				}
				for _, item := range block.OfToolResult.Content {
					if item.OfImage != nil {
						images++
					}
					if item.OfText != nil && strings.Contains(item.OfText.Text, "iVBOR") {
						t.Fatal("image bytes leaked into script output")
					}
				}
			}
		}
		if images != 2 {
			t.Fatalf("model received %d images, want 2; text=%v", images, backgroundResultTexts(req.Messages, "program"))
		}
		text := strings.Join(backgroundResultTexts(req.Messages, "program"), " ")
		if !strings.Contains(text, "extra builtin ran") {
			t.Fatalf("missing child results: %s", text)
		}
		return backgroundMessage(t), nil
	})
	eng := NewEngine(Config{Client: client, Tools: registry, Hooks: hook.NewRuntime(hook.DefaultConfig()), Permissions: permission.NewService(permission.ModeConfirm), MaxTurns: 3,
		OnToolStart: func(name string, _ json.RawMessage, id string) {
			starts++
			if name != tool.BatchToolName || id != "program" {
				t.Errorf("wrong start event: %s %s", name, id)
			}
		},
		OnToolDone: func(name, output string, isError bool, id string) {
			finished++
			if name != tool.BatchToolName || id != "program" || isError || !strings.Contains(output, "extra builtin ran") {
				t.Errorf("wrong completion event: %s %s error=%v output=%s", name, id, isError, output)
			}
		},
	})
	result := eng.RunWithHistory(t.Context(), RunRequest{SessionID: "bound-session", AgentConfig: agent.AgentConfig{ID: "main", Role: agent.AgentRoleMain, WorkDir: dir, Prompt: "Inspect two images"}})
	if result.AgentResult.Error != "" || builtinCalls != 1 || calls != 2 || starts != 1 || finished != 1 {
		t.Fatalf("run failed: %+v builtin calls=%d model calls=%d starts=%d finished=%d", result.AgentResult, builtinCalls, calls, starts, finished)
	}
}

func TestPTCExtraBuiltinRespectsRuntimeAllowlist(t *testing.T) {
	registry := tool.NewRegistry()
	registry.Register(tool.NewBatchToolWithPTC(tool.DefaultBatchLimits, true), &backgroundTestTool{name: tool.DiffToolName, run: func(context.Context) *tool.ContentBlock {
		t.Error("denied child ran")
		return tool.Result("unexpected execution")
	}})
	executor := NewToolExecutorWithPermissions(registry, nil, permission.NewService(permission.ModeBypass)).WithAllowedTools([]string{tool.BatchToolName})
	uctx := &tool.UseContext{SessionID: "current", AgentRole: "main", BatchTools: registry.All, BatchLookup: registry.Find}
	uctx.BatchDispatch = func(ctx context.Context, name string, input json.RawMessage) (*tool.ContentBlock, error) {
		return executor.Execute(ctx, ToolCall{Name: name, Input: input}, ToolEnv{UseContext: uctx}).Content, nil
	}
	input, _ := json.Marshal(map[string]string{"code": `console.log((await tools.Diff({})).content)`})
	out := executor.Execute(t.Context(), ToolCall{Name: tool.BatchToolName, Input: input}, ToolEnv{UseContext: uctx})
	if out.IsError || out.Content == nil || !strings.Contains(out.Content.Text, "allowed_tools") {
		t.Fatalf("allowlist not enforced: %+v", out.Content)
	}
}
