package engine

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/contextcompression"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

func TestForkSourcePreservesIndependentArchiveForDelegation(t *testing.T) {
	reg := tool.NewRegistry()
	for _, name := range []string{tool.TaskToolName, tool.SubagentToolName} {
		reg.Register(&forkContextTool{backgroundTestTool: backgroundTestTool{name: name}})
	}
	eng := NewEngine(Config{Tools: reg})
	messages := []sdk.MessageParam{
		sdk.NewUserMessage(sdk.NewTextBlock("older task")),
		sdk.NewAssistantMessage(sdk.NewTextBlock(strings.Repeat("exact archived evidence ", 200))),
		sdk.NewUserMessage(sdk.NewTextBlock("current task")),
		sdk.NewAssistantMessage(sdk.NewToolUseBlock("current-call", map[string]any{}, "Task")),
	}
	state := contextcompression.New()
	if err := state.Sync(messages); err != nil {
		t.Fatal(err)
	}
	ref, err := state.Compress(contextcompression.Request{Start: "m2", End: "m2", Summary: "older answer"})
	if err != nil {
		t.Fatal(err)
	}
	view, err := state.Messages()
	if err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{tool.TaskToolName, tool.SubagentToolName, "alias-" + tool.TaskToolName, "alias-" + tool.SubagentToolName} {
		t.Run(name, func(t *testing.T) {
			inherited := eng.forkSource(name, view, NewWorkingSet(), state)
			if inherited.Compression == nil || inherited.Compression == state {
				t.Fatal("delegation archive missing or shared state")
			}
			found, err := inherited.Compression.Search("exact archived evidence", 0, 10)
			if err != nil || found["total"].(int) != 1 {
				t.Fatalf("archived evidence lost: %v %v", found, err)
			}
			if err := inherited.Compression.Restore(ref, false, 0); err != nil {
				t.Fatal(err)
			}
			next, err := inherited.Compression.Messages()
			if err != nil {
				t.Fatal(err)
			}
			if err := inherited.Compression.Sync(append(next, sdk.NewAssistantMessage(sdk.NewTextBlock("child only")))); err != nil {
				t.Fatal(err)
			}
			after, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Fatal("child restore/append mutated parent archive")
			}
		})
	}
}

type forkContextTool struct {
	backgroundTestTool
	capture func(*tool.UseContext)
}

func (t *forkContextTool) Aliases() []string { return []string{"alias-" + t.name} }
func (t *forkContextTool) Invoke(_ context.Context, u *tool.UseContext, _ json.RawMessage) (*tool.ContentBlock, error) {
	if t.capture != nil {
		t.capture(u)
	}
	return tool.Result("captured"), nil
}

func TestOrdinaryToolReceivesNoParentArchive(t *testing.T) {
	for _, name := range []string{tool.ViewToolName, tool.BashToolName, tool.BatchToolName, "CodeGraph"} {
		t.Run(name, func(t *testing.T) {
			captured := false
			reg := tool.NewRegistry()
			reg.Register(&forkContextTool{backgroundTestTool: backgroundTestTool{name: name}, capture: func(u *tool.UseContext) {
				captured = true
				if u.ParentContext.Compression != nil || len(u.ParentContext.Messages) != 0 || len(u.ParentContext.WorkingSet) != 0 {
					t.Fatal("ordinary tool received parent archive")
				}
			}})
			client := &persistentClient{respond: func(index int, _ cpanthropic.MessageRequest) (*sdk.Message, error) {
				if index == 0 {
					return backgroundMessage(t, backgroundCall("read", name, map[string]any{})), nil
				}
				return backgroundMessage(t), nil
			}}
			eng := NewEngine(Config{Client: client, Tools: reg, ModelName: "test", MaxTurns: 2, Permissions: permission.NewService(permission.ModeUltra)})
			history := []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("archived request")), sdk.NewAssistantMessage(sdk.NewTextBlock("archived answer"))}
			state := contextcompression.New()
			if err := state.Sync(history); err != nil {
				t.Fatal(err)
			}
			result := eng.RunWithHistory(t.Context(), RunRequest{AgentConfig: agent.AgentConfig{ID: "main", Role: agent.AgentRoleMain, WorkDir: t.TempDir(), Prompt: "continue", MaxTurns: 2}, Messages: history, Compression: state})
			if result.AgentResult.Error != "" || !captured {
				t.Fatalf("tool not invoked: %+v captured=%v", result.AgentResult, captured)
			}
		})
	}
}

func TestCheckpointCompressionSnapshotIsIndependent(t *testing.T) {
	history := []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("task"))}
	state := contextcompression.New()
	if err := state.Sync(history); err != nil {
		t.Fatal(err)
	}
	var checkpoints []agent.Checkpoint
	req := RunRequest{Compression: state, Checkpoint: func(cp agent.Checkpoint) error { checkpoints = append(checkpoints, cp); return nil }}
	if err := req.saveCheckpoint("first", history, nil, agent.TokenUsage{}, false); err != nil {
		t.Fatal(err)
	}
	next := append(append([]sdk.MessageParam(nil), history...), sdk.NewAssistantMessage(sdk.NewTextBlock("new response")))
	if err := state.Sync(next); err != nil {
		t.Fatal(err)
	}
	if err := req.saveCheckpoint("second", next, nil, agent.TokenUsage{}, false); err != nil {
		t.Fatal(err)
	}
	if len(checkpoints[0].Compression.Sources) != 1 || !reflect.DeepEqual(checkpoints[0].Compression.Active, []string{"m1"}) {
		t.Fatal("later checkpoint changed retained snapshot")
	}
	checkpoints[1].Compression.Active[0] = "checkpoint-only"
	checkpoints[1].Compression.Sources[0].Ref = "checkpoint-only"
	if state.Active[0] != "m1" || state.Sources[0].Ref != "m1" || checkpoints[0].Compression.Sources[0].Ref != "m1" {
		t.Fatal("checkpoint state containers alias the live state")
	}
}
