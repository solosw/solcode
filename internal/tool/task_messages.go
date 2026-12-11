package tool

import (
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
	return params.Action == "send" || (params.Action == "history" && params.HistoryKind == "mailbox")
}

func taskMessageScope(uctx *UseContext) agent.MessageScope {
	scope := agent.MessageScope{Scope: taskScope(uctx)}
	if uctx != nil {
		scope.RunID = uctx.RunID
		scope.SwarmID = uctx.SwarmID
		scope.Main = uctx.AgentRole == "" || uctx.AgentRole == "main"
	}
	return scope
}
