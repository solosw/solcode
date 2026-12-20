package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/solosw/solcode/internal/agent"
)

func botMain(u *UseContext) bool {
	return u != nil && u.PermissionMode == "bot" && (u.AgentRole == "" || u.AgentRole == string(agent.AgentRoleMain))
}

// The Task decoder otherwise ignores unknown fields and treats null like omission.
// Check both the graph defaults and every item before starting any child.
func validateTaskPlacement(u *UseContext, input json.RawMessage, action string) error {
	var root map[string]any
	if err := json.Unmarshal(input, &root); err != nil {
		return err
	}
	check := func(fields map[string]any) error {
		for key, value := range fields {
			switch strings.ToLower(key) {
			case "swarm_id", "bot_swarm_id", "workspace_mode", "work_dir", "workdir", "project_dir", "cwd", "path", "workspace_path":
				return fmt.Errorf("%s is host-controlled; use swarm and workspace", key)
			case "swarm", "workspace":
				if !botMain(u) {
					return fmt.Errorf("swarm and workspace require the Bot main agent")
				}
				if action != "" && action != "run" && action != "spawn" {
					return fmt.Errorf("swarm and workspace only apply when creating children with spawn or run")
				}
				if value == nil {
					return fmt.Errorf("%s cannot be null", key)
				}
				if strings.EqualFold(key, "workspace") && value != "shared" && value != "empty" && value != "git" {
					return fmt.Errorf("workspace must be shared, empty, or git")
				}
			}
		}
		return nil
	}
	if err := check(root); err != nil {
		return err
	}
	for key, value := range root {
		if !strings.EqualFold(key, "tasks") {
			continue
		}
		items, _ := value.([]any)
		for i, item := range items {
			fields, _ := item.(map[string]any)
			if err := check(fields); err != nil {
				return fmt.Errorf("tasks[%d]: %w", i, err)
			}
		}
	}
	return nil
}

func taskHostSwarm(ctx context.Context, u *UseContext) (string, agent.WorkspaceMode) {
	if group, ok := agent.SwarmFromContext(ctx); ok {
		return group.ID, group.WorkspaceMode
	}
	return u.SwarmID, u.WorkspaceMode
}

func prepareTaskWorkspaces(ctx context.Context, u *UseContext, tasks []TaskItem, params TaskParams) error {
	if !botMain(u) {
		return nil
	}
	hostID, hostMode := taskHostSwarm(ctx, u)
	var autoMode agent.WorkspaceMode
	groupID := u.BotSwarmID
	for i := range tasks {
		task := &tasks[i]
		if task.AgentID != "" {
			if task.Swarm != nil || task.Workspace != nil || (len(params.Tasks) == 0 && (params.Swarm != nil || params.Workspace != nil)) {
				return fmt.Errorf("cannot change swarm or workspace on resume")
			}
			continue
		}
		swarm, workspace := task.Swarm, task.Workspace
		if swarm == nil {
			swarm = params.Swarm
		}
		if workspace == nil {
			workspace = params.Workspace
		}
		if workspace != nil {
			switch *workspace {
			case "shared":
				task.workspaceMode = agent.WorkspaceShared
			case "empty":
				task.workspaceMode = agent.WorkspaceEmpty
			case "git":
				task.workspaceMode = agent.WorkspaceWorktree
			default:
				return fmt.Errorf("workspace must be shared, empty, or git")
			}
		}
		if hostID != "" {
			if (swarm != nil && !*swarm) || (workspace != nil && task.workspaceMode != hostMode) {
				return fmt.Errorf("cannot override the host /swarm group or workspace policy")
			}
			task.swarmID, task.workspaceMode = hostID, hostMode
			continue
		}
		if swarm == nil || !*swarm {
			if workspace == nil {
				task.workspaceMode = agent.WorkspaceShared
			}
			continue
		}
		if workspace == nil {
			if autoMode == "" {
				group, err := agent.NewSwarmContext(ctx, firstNonEmpty(u.ProjectDir, u.WorkDir))
				if err != nil {
					return fmt.Errorf("start swarm: %w", err)
				}
				autoMode = group.WorkspaceMode
			}
			task.workspaceMode = autoMode
		}
		if groupID == "" {
			groupID = agent.NewID("swarm")
		}
		task.swarmID = groupID
	}
	return nil
}

// Parallel graph items must not change each other's group or the parent scope.
func (task TaskItem) useContext(parent *UseContext) *UseContext {
	if task.workspaceMode == "" {
		return parent
	}
	u := *parent
	u.SwarmID, u.WorkspaceMode = task.swarmID, task.workspaceMode
	return &u
}
