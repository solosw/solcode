package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/solosw/solcode/internal/trigger"
)

const EventToolName = "Event"

type eventTool struct{ BaseTool }

type eventParams struct {
	Action string `json:"action"`
	ID     string `json:"id,omitempty"`
	trigger.Spec
}

func NewEventTool() Tool        { return &eventTool{} }
func (*eventTool) Name() string { return EventToolName }
func (*eventTool) Description() string {
	return "Proactively schedule a continuation when progress depends on unfinished work without a completion notification. Use @until with check to wake once, then verify the outcome and continue. Include the next step in prompt. Reserve ongoing monitoring for user requests. check runs a project script file and wakes the model only on success with nonempty stdout. list shows pending schedules. cancel removes one by id. Do not manage hooks. Continue independent work without polling."
}
func (*eventTool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"action"}, "properties": map[string]any{
		"action": map[string]any{"type": "string", "enum": []string{"schedule", "list", "cancel"}},
		"id":     map[string]any{"type": "string", "description": "Pending schedule ID for cancel"},
		"name":   map[string]any{"type": "string", "description": "Event name for schedule"},
		"prompt": map[string]any{"type": "string", "description": "Message for the next turn, required unless check is set"},
		"cron":   map[string]any{"type": "string", "description": "Five-field cron in backend local time, optionally with leading seconds. @until 30s checks every 30s and stops on first delivery, @every 5m repeats, @once 5m or @once RFC3339 runs once. Omit for immediate delivery."},
		"check":  map[string]any{"type": "string", "description": "Path to a script file relative to the project directory. No shell commands or hook names."},
	}}
}
func (*eventTool) IsReadOnly(input json.RawMessage) bool {
	var p eventParams
	return json.Unmarshal(input, &p) == nil && p.Action == "list"
}
func (*eventTool) IsDestructive(input json.RawMessage) bool {
	var p eventParams
	return json.Unmarshal(input, &p) == nil && p.Action == "schedule" && (p.Cron != "" || p.Check != "")
}
func parseEventParams(input json.RawMessage) (eventParams, error) {
	var p eventParams
	if !json.Valid(input) {
		return p, fmt.Errorf("expected a single JSON object")
	}
	d := json.NewDecoder(bytes.NewReader(input))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return p, err
	}
	switch p.Action {
	case "schedule":
		if p.ID != "" {
			return p, fmt.Errorf("id is assigned when scheduling")
		}
	case "list", "cancel":
		if p.Spec != (trigger.Spec{}) {
			return p, fmt.Errorf("%s does not accept scheduling fields", p.Action)
		}
		if p.Action == "list" && p.ID != "" {
			return p, fmt.Errorf("list does not accept id")
		}
		if p.Action == "cancel" && strings.TrimSpace(p.ID) == "" {
			return p, fmt.Errorf("id is required for cancel")
		}
	default:
		return p, fmt.Errorf("expected action schedule, list or cancel")
	}
	return p, nil
}
func (*eventTool) ValidateInput(_ context.Context, input json.RawMessage) error {
	_, err := parseEventParams(input)
	return err
}
func (*eventTool) Invoke(ctx context.Context, u *UseContext, input json.RawMessage) (*ContentBlock, error) {
	if u == nil || (u.AgentRole != "" && u.AgentRole != "main") || !trigger.Available(ctx) {
		return ErrorResult("Event requires an attached main session with scheduling enabled"), nil
	}
	p, err := parseEventParams(input)
	if err != nil {
		return ErrorResult(err.Error()), nil
	}
	if u.PermissionMode == "plan" && p.Action != "list" {
		return ErrorResult("plan mode cannot change events"), nil
	}
	var result any
	switch p.Action {
	case "schedule":
		var id string
		id, err = trigger.Schedule(ctx, "custom", p.Spec)
		result = map[string]string{"id": id, "status": "accepted"}
	case "list":
		var pending []trigger.Pending
		pending, err = trigger.List(ctx)
		if pending == nil {
			pending = []trigger.Pending{}
		}
		result = map[string]any{"pending": pending}
	case "cancel":
		err = trigger.Cancel(ctx, p.ID)
		result = map[string]string{"id": p.ID, "status": "cancelled"}
	}
	if err != nil {
		return ErrorResult(err.Error()), nil
	}
	data, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return Result(string(data)), nil
}
