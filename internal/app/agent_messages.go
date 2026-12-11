package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/permission"
)

type agentMessagePromptKey struct{}

func (a *App) configureAgentMessaging() {
	a.Coordinator.SetMessageHandler(func(message agent.Message) {
		if !message.RecipientMain || message.DeliveredAt != nil {
			return
		}
		a.triggerMu.Lock()
		state := a.triggerSessions[triggerKey(message.RecipientSessionID, message.ProjectDir)]
		var notify func()
		if state != nil {
			state.parentID = message.RecipientID
			state.paused = false
			notify = state.notify
		}
		a.triggerMu.Unlock()
		if notify != nil {
			notify()
		}
	})
	a.Coordinator.SetMessageResumer(a.refreshMessageRecipient)
}

func parentMessageScope(cfg agent.AgentConfig) agent.Scope {
	id := cfg.ParentSessionID
	if id == "" {
		id = string(cfg.ID)
	}
	return agent.Scope{ParentID: cfg.ID, ParentSessionID: id, WorkDir: cfg.ProjectWorkDir()}
}

func (a *App) configureAgentMessageEngine(ec *engine.Config) {
	ec.PendingAgentMessages = func(ctx context.Context, cfg agent.AgentConfig) ([]agent.Message, error) {
		if a.Coordinator == nil || (cfg.Role != "" && cfg.Role != agent.AgentRoleMain) {
			return nil, nil
		}
		scope := parentMessageScope(cfg)
		a.triggerMu.Lock()
		if state := a.triggerSessions[triggerKey(scope.ParentSessionID, scope.WorkDir)]; state != nil {
			state.parentID = scope.ParentID
		}
		a.triggerMu.Unlock()
		return a.Coordinator.ParentMessages(ctx, scope)
	}
	ec.AckAgentMessages = func(ctx context.Context, cfg agent.AgentConfig, ids []string) error {
		if a.Coordinator == nil {
			return fmt.Errorf("agent mailbox is unavailable")
		}
		return a.Coordinator.AckParentMessages(ctx, parentMessageScope(cfg), ids)
	}
}

// agentMessagePromptIndex recognizes a wake prompt already accepted before a
// crash or failed receipt. Only a host-created wake carries this context value.
func agentMessagePromptIndex(ctx context.Context, messages []sdk.MessageParam) int {
	prompt, _ := ctx.Value(agentMessagePromptKey{}).(string)
	if prompt == "" {
		return -1
	}
	for i, message := range messages {
		if message.Role != sdk.MessageParamRoleUser {
			continue
		}
		for _, block := range message.Content {
			if block.OfText != nil && block.OfText.Text == prompt {
				return i
			}
		}
	}
	return -1
}

func (a *App) refreshMessageRecipient(ctx context.Context, original agent.AgentConfig) (agent.AgentConfig, error) {
	if err := ctx.Err(); err != nil {
		return original, err
	}
	if a.Permissions == nil || !a.Permissions.DelegationEnabled() {
		return original, fmt.Errorf("current permissions disable agent message resume")
	}
	if a.Permissions.Mode() == permission.ModeBypass && !agent.IsBuiltinType(original.AgentType) {
		return original, fmt.Errorf("bypass cannot resume agent_type %q", original.AgentType)
	}
	if a.Tools == nil || a.Tools.Find("Task") == nil {
		return original, fmt.Errorf("Task is unavailable")
	}
	request, _ := json.Marshal(map[string]string{"action": "resume", "agent_id": string(original.ID), "agent_type": original.AgentType})
	if decision := a.Permissions.Check(a.Tools.Find("Task"), request); !decision.Allowed {
		return original, fmt.Errorf("agent message resume denied: %s", decision.Reason)
	}
	var cfg config.Config
	settings := a.subagentSettings.Load()
	if settings == nil {
		return original, fmt.Errorf("host agent configuration is unavailable")
	}
	if err := json.Unmarshal(settings.configJSON, &cfg); err != nil {
		return original, err
	}
	role := agent.RoleDefinition{}
	if original.AgentType != "" {
		var err error
		role, err = agent.LoadRole(original.AgentType, original.ProjectWorkDir())
		if err != nil {
			return original, err
		}
	}
	original.RoleInstructions = role.Instructions
	original.AllowedTools = agent.IntersectTools(original.AllowedTools, role.AllowedTools)
	model := strings.TrimSpace(role.Model)
	if model == "" {
		model = strings.TrimSpace(cfg.Subagents.Model)
	}
	if model == "fast" {
		model = cfg.FastModel
	}
	if model == "" {
		model = cfg.Model
	}
	original.Model = model
	original.MaxContextTokens = cfg.ContextLimitForModel(model)
	return original, nil
}
