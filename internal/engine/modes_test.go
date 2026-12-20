package engine

import (
	"context"
	"slices"
	"testing"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

func TestEngineExposesTaskControlAcrossModesAndRoles(t *testing.T) {
	for _, tc := range []struct {
		name            string
		mode            permission.Mode
		role            agent.AgentRole
		bypassSubagents bool
	}{
		{"bot", permission.ModeBot, agent.AgentRoleMain, false},
		{"plan", permission.ModePlan, agent.AgentRoleMain, false},
		{"bypass default", permission.ModeBypass, agent.AgentRoleMain, false},
		{"bypass enabled", permission.ModeBypass, agent.AgentRoleMain, true},
		{"yolo enabled", "yolo", agent.AgentRoleMain, true},
		{"plan with bypass enabled", permission.ModePlan, agent.AgentRoleMain, true},
		{"bypass task agent", permission.ModeBypass, agent.AgentRoleTask, true},
		{"bypass sub agent", permission.ModeBypass, agent.AgentRoleSub, true},
		{"goal", permission.ModeGoal, agent.AgentRoleMain, false},
		{"ultra", permission.ModeUltra, agent.AgentRoleMain, false},
		{"legacy ultra", "ultrl", agent.AgentRoleMain, false},
		{"task agent", permission.ModeUltra, agent.AgentRoleTask, false},
		{"sub agent", permission.ModeUltra, agent.AgentRoleSub, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := tool.NewRegistry()
			registry.Register(tool.NewTaskTool(nil), tool.NewSubagentTool(nil), tool.NewModeSwitchTool(nil))
			client := &prefixCaptureClient{}
			eng := NewEngine(Config{Client: client, Tools: registry, ModelName: "test", MaxTurns: 1, Permissions: permission.NewServiceWithConfig(permission.Config{Mode: tc.mode, BypassSubagents: tc.bypassSubagents})})
			result := eng.Run(context.Background(), agent.AgentConfig{ID: "test", Role: tc.role, Prompt: "Task", MaxTurns: 1, WorkDir: t.TempDir()})
			if result.Error != "" || len(client.tools) != 1 {
				t.Fatalf("result = %+v, requests = %d", result, len(client.tools))
			}
			var taskVisible bool
			for _, name := range client.tools[0] {
				taskVisible = taskVisible || name == tool.TaskToolName
				if name == tool.SubagentToolName {
					t.Fatal("Subagent is internal and should never be exposed directly")
				}
			}
			if !taskVisible {
				t.Fatalf("Task messaging controls must remain visible; tools = %v", client.tools[0])
			}
		})
	}
}

func TestBotToolCatalogByRole(t *testing.T) {
	reg := tool.NewRegistry()
	registerCoreStubs(reg)
	reg.Register(tool.ContextTools(nil)...)
	reg.Register(tool.NewWriteMemoryTool(nil), tool.NewAskParentTool(nil), tool.NewReplyChildTool(nil), tool.NewSubagentTool(nil), &stubTool{name: tool.EventToolName})
	for _, disableSearch := range []bool{false, true} {
		client := &prefixCaptureClient{}
		perms := permission.NewService(permission.ModeBot)
		eng := NewEngine(Config{Client: client, Tools: reg, Permissions: perms, DisableToolSearch: disableSearch, MaxTurns: 1})
		for _, role := range []agent.AgentRole{agent.AgentRoleTask, agent.AgentRoleSub, agent.AgentRoleMain, ""} {
			result := eng.Run(t.Context(), agent.AgentConfig{ID: "test", Role: role, WorkDir: t.TempDir(), Prompt: "office documents mcp__office__cli"})
			if result.Error != "" {
				t.Fatal(result.Error)
			}
			got := client.tools[len(client.tools)-1]
			if role == "" || role == agent.AgentRoleMain {
				want := []string{"Task", "ReplyChild", "AskUser", "TodoWrite", "acp_status", "compress", "decompress", "search_context", "WriteMemory"}
				slices.Sort(want)
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Fatalf("Bot main tools = %v, want %v", got, want)
				}
				continue
			}
			for _, name := range []string{"AskUser", "ModeSwitch", "Event", "ReplyChild", "Subagent"} {
				if slices.Contains(got, name) {
					t.Fatalf("%s leaked to %s: %v", name, role, got)
				}
			}
			for _, name := range []string{"BatchTool", "AskParent", "Task"} {
				if !slices.Contains(got, name) {
					t.Fatalf("%s missing from %s: %v", name, role, got)
				}
			}
		}
	}
}

func TestBypassSubagentToggleControlsDelegationButKeepsMessaging(t *testing.T) {
	permissions := permission.NewService(permission.ModeBypass)
	registry := tool.NewRegistry()
	invocations := 0
	for _, name := range []string{tool.TaskToolName, tool.SubagentToolName} {
		registry.Register(&backgroundTestTool{name: name, run: func(context.Context) *tool.ContentBlock {
			invocations++
			return tool.Result("ran")
		}})
		permissions.AllowTool(name)
	}
	client := &prefixCaptureClient{}
	eng := NewEngine(Config{Client: client, Tools: registry, ModelName: "test", MaxTurns: 1, Permissions: permissions})
	executor := NewToolExecutorWithPermissions(registry, nil, permissions)
	workDir := t.TempDir()
	for index, enabled := range []bool{false, true, false} {
		permissions.SetBypassSubagents(enabled)
		result := eng.Run(t.Context(), agent.AgentConfig{ID: "main", Role: agent.AgentRoleMain, WorkDir: workDir, Prompt: "Task"})
		if result.Error != "" {
			t.Fatal(result.Error)
		}
		visible := false
		for _, name := range client.tools[index] {
			visible = visible || name == tool.TaskToolName
		}
		if !visible {
			t.Fatalf("Task messaging disappeared when delegation toggled: enabled=%v, tools=%v", enabled, client.tools[index])
		}
		for _, name := range []string{tool.TaskToolName, tool.SubagentToolName} {
			before := invocations
			out := executor.Execute(t.Context(), ToolCall{Name: name, Input: []byte(`{"agent_type":"worker"}`)}, ToolEnv{UseContext: &tool.UseContext{WorkDir: workDir, AgentID: "main", PermissionMode: "bypass"}})
			if out.IsError == enabled || (invocations > before) != enabled {
				t.Fatalf("%s ignored toggle: enabled=%v, output=%+v, invocations=%d", name, enabled, out, invocations-before)
			}
		}
	}
}
