package tool

import (
	"context"
	"encoding/json"

	"github.com/solosw/solcode/internal/agent"
)

// TaskMessageCall identifies control operations that do not delegate new work.
func TaskMessageCall(input json.RawMessage) bool {
	var params struct {
		Action      string `json:"action"`
		HistoryKind string `json:"history_kind"`
	}
	if json.Unmarshal(input, &params) != nil {
		return false
	}
	return taskMessageAction(params.Action, params.HistoryKind)
}

func taskMessageAction(action, kind string) bool {
	return action == "send" || (action == "history" && kind == "mailbox")
}

func (t *taskTool) taskMessageScope(ctx context.Context, uctx *UseContext, id agent.AgentID) (agent.MessageScope, error) {
	scope := agent.MessageScope{Scope: taskScope(uctx)}
	if uctx != nil {
		scope.RunID = uctx.RunID
		scope.SwarmID = uctx.SwarmID
		scope.Main = uctx.AgentRole == "" || uctx.AgentRole == "main"
	}
	if !botMain(uctx) {
		return scope, nil
	}
	scope.SwarmID, _ = taskHostSwarm(ctx, uctx)
	if scope.SwarmID != "" || id == "" || id == scope.ParentID {
		return scope, nil
	}
	// Resume may change the current parent, but never the mailbox owner.
	target, err := t.coordinator.Get(ctx, id, scope.Scope)
	if err != nil {
		return scope, err
	}
	if target.MessageRootID == scope.ParentID && target.MessageRootSessionID == scope.ParentSessionID {
		scope.SwarmID = target.Config.SwarmID
	}
	return scope, nil
}
