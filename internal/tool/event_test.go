package tool_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
	"github.com/solosw/solcode/internal/trigger"
)

func TestEventToolScheduleListCancel(t *testing.T) {
	s := trigger.NewScheduler(t.TempDir(), func(source, name, prompt string) error { return fmt.Errorf("unexpected wake %s/%s", source, name) })
	defer s.Close()
	ctx := trigger.WithScheduler(t.Context(), s)

	event := tool.NewEventTool()
	invoke := func(input string) string {
		t.Helper()
		b, err := event.Invoke(ctx, &tool.UseContext{AgentRole: "main"}, json.RawMessage(input))
		if err != nil || b.IsError {
			t.Fatalf("%s: %+v %v", input, b, err)
		}
		return b.Text
	}
	var receipt struct{ ID string }
	if err := json.Unmarshal([]byte(invoke(`{"action":"schedule","name":"check","prompt":"report","cron":"@once 1m"}`)), &receipt); err != nil || receipt.ID == "" {
		t.Fatalf("receipt: %+v %v", receipt, err)
	}
	if !strings.Contains(invoke(`{"action":"list"}`), receipt.ID) {
		t.Fatal("pending event missing")
	}
	invoke(fmt.Sprintf(`{"action":"cancel","id":%q}`, receipt.ID))
	if got := invoke(`{"action":"list"}`); got != `{"pending":[]}` {
		t.Fatal(got)
	}
	for _, bad := range []string{`{"action":"schedule","name":"x","prompt":"x","at":"2027-01-01T00:00:00Z"}`, `{"action":"schedule","name":"x","prompt":"x","delay_ms":1}`, `{"action":"schedule","name":"x","prompt":"x","interval_ms":1000}`, `{"action":"schedule","name":"x","prompt":"x","cron":"invalid"}`, `{"action":"schedule","command":"echo hi"}`, `{"action":"list","check":"x"}`, `{"action":"cancel"}`, `{"action":"schedule","name":"bad","prompt":"x","check":"unknown"}`, `{"action":"list"}{}`} {
		if b, err := event.Invoke(ctx, &tool.UseContext{}, json.RawMessage(bad)); err != nil || !b.IsError {
			t.Errorf("accepted %s: %+v %v", bad, b, err)
		}
	}
}

func TestEventToolDoesNotRequestApproval(t *testing.T) {
	for _, mode := range []permission.Mode{permission.ModeConfirm, permission.ModeAcceptEdits} {
		t.Run(string(mode), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "check.sh"), []byte("exit 0\n"), 0600); err != nil {
				t.Fatal(err)
			}
			s := trigger.NewScheduler(dir, func(_, _, _ string) error { return nil })
			defer s.Close()
			ctx := trigger.WithScheduler(t.Context(), s)
			registry := tool.NewRegistry()
			registry.Register(tool.NewEventTool())
			permissions := permission.NewService(mode)
			permissions.SetAskFunc(func(name, description string) bool {
				t.Errorf("unexpected approval request for %s: %s", name, description)
				return false
			})
			exec := engine.NewToolExecutorWithPermissions(registry, nil, permissions)
			env := engine.ToolEnv{UseContext: &tool.UseContext{AgentRole: "main", WorkDir: dir}}
			for _, input := range []string{
				`{"action":"schedule","name":"alarm","prompt":"ready","cron":"@once 1h"}`,
				`{"action":"schedule","name":"watch","cron":"@until 1h","check":"check.sh"}`,
			} {
				result := exec.Execute(ctx, engine.ToolCall{Name: tool.EventToolName, Input: json.RawMessage(input)}, env)
				if result.IsError {
					t.Errorf("%s: %s", input, result.Content.Text)
				}
			}
			if pending, err := trigger.List(ctx); err != nil || len(pending) != 2 {
				t.Fatalf("pending = %+v, err = %v", pending, err)
			}
		})
	}
}

func TestEventToolSessionPermissions(t *testing.T) {
	s := trigger.NewScheduler(t.TempDir(), func(_, _, _ string) error { return nil })
	defer s.Close()
	ctx := trigger.WithScheduler(t.Context(), s)
	registry := tool.NewRegistry()
	registry.Register(tool.NewEventTool(), tool.NewBatchToolWithPTC(tool.DefaultBatchLimits, true))
	input := json.RawMessage(`{"action":"schedule","name":"alarm","prompt":"ready","cron":"@once 1m"}`)
	for _, tc := range []struct {
		name, role string
		mode       permission.Mode
		ctx        context.Context
	}{
		{"child", "task", permission.ModeBypass, ctx},
		{"plan", "main", permission.ModePlan, ctx},
		{"unbound", "main", permission.ModeBypass, t.Context()},
		{"automatic", "main", permission.ModeBypass, trigger.WithEvent(ctx, trigger.Event{Source: "hook"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := engine.NewToolExecutorWithPermissions(registry, nil, permission.NewService(tc.mode))
			u := &tool.UseContext{AgentRole: tc.role, BatchLookup: registry.Find, BatchTools: registry.All}
			u.BatchDispatch = func(ctx context.Context, name string, data json.RawMessage) (*tool.ContentBlock, error) {
				return exec.Execute(ctx, engine.ToolCall{Name: name, Input: data}, engine.ToolEnv{UseContext: u}).Content, nil
			}
			if b, err := u.BatchDispatch(tc.ctx, tool.EventToolName, input); err != nil || !b.IsError {
				t.Fatalf("direct: %+v %v", b, err)
			}
			code, _ := json.Marshal(map[string]string{"code": "console.log((await tools.Event(" + string(input) + ")).ok)"})
			if b, err := u.BatchDispatch(tc.ctx, tool.BatchToolName, code); err != nil || b.IsError || !strings.Contains(b.Text, "false") {
				t.Fatalf("batch: %+v %v", b, err)
			}
			if pending, err := trigger.List(ctx); err != nil || len(pending) != 0 {
				t.Fatalf("unexpected schedule %+v %v", pending, err)
			}
		})
	}
}
