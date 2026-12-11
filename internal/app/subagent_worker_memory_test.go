package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/scion"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/tool"
)

type workerMemoryClient struct {
	calls  int
	status string
}

func (c *workerMemoryClient) Create(ctx context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.calls > 0 {
		var result struct {
			Sources map[string]struct {
				Status string          `json:"status"`
				Data   json.RawMessage `json:"data"`
			} `json:"sources"`
		}
		found := false
		for i := len(req.Messages) - 1; i >= 0 && !found; i-- {
			for _, b := range req.Messages[i].Content {
				if b.OfToolResult == nil {
					continue
				}
				for _, content := range b.OfToolResult.Content {
					if content.OfText != nil && json.Unmarshal([]byte(content.OfText.Text), &result) == nil {
						found = true
						break
					}
				}
			}
		}
		if !found || result.Sources["memory"].Status != c.status {
			return nil, fmt.Errorf("worker memory status=%s want=%s found=%v", result.Sources["memory"].Status, c.status, found)
		}
		if c.calls == 1 && c.status == "ok" && !strings.Contains(string(result.Sources["memory"].Data), "worker-memory-marker") {
			return nil, fmt.Errorf("host memory entry missing")
		}
		if c.calls == 2 && result.Sources["context"].Status != "ok" {
			return nil, fmt.Errorf("worker-local context search failed")
		}
	}
	source := "memory"
	if c.calls == 1 {
		source = "all"
	}
	raw := fmt.Sprintf(`{"id":"memory","type":"message","role":"assistant","model":"worker-test","stop_reason":"tool_use","content":[{"type":"tool_use","id":"read-%d","name":"search_context","input":{"source":%q,"query":"worker-memory-marker"}}],"usage":{"input_tokens":1,"output_tokens":1}}`, c.calls, source)
	if c.calls == 2 {
		raw = `{"id":"memory","type":"message","role":"assistant","model":"worker-test","stop_reason":"end_turn","content":[{"type":"text","text":"memory complete"}],"usage":{"input_tokens":1,"output_tokens":1}}`
	}
	c.calls++
	var message sdk.Message
	err := json.Unmarshal([]byte(raw), &message)
	return &message, err
}

func TestNativeSubagentRunnerMemoryReader(t *testing.T) {
	for _, mode := range []string{"enabled", "disabled", "denied"} {
		t.Run(mode, func(t *testing.T) {
			application := newMemoryWriterApp(t)
			application.Tools = tool.NewRegistry()
			application.Tools.Register(tool.NewSearchContextTool(application))
			application.Permissions = permission.NewServiceWithConfig(application.Config.Permissions)
			cfg := workerAgent(t)
			cfg.ProjectDir = application.Config.WorkDir
			cfg.WorkspaceMode = agent.WorkspaceEmpty
			cfg.Prompt = "memory-proxy-test worker-memory-marker"
			cfg.Description = map[string]string{"enabled": "ok", "disabled": "unavailable", "denied": "error"}[mode]
			if _, err := application.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: "worker-memory-marker use the existing host reader", Kind: "fact", Scope: "project", SessionID: string(cfg.ID), WorkDir: cfg.ProjectDir}); err != nil {
				t.Fatal(err)
			}
			if mode == "disabled" {
				application.Config.Memory.Enabled = false
			}
			if mode == "denied" {
				application.Permissions.DenyTool(tool.SearchContextToolName)
			}
			var reads, tools atomic.Int32
			runner := newTestSubagentRunner(t, func() (scion.WorkerInit, error) {
				init := workerTestInit()
				init.Config.Memory.Enabled = mode != "disabled"
				init.Tools = []tool.ToolInfo{{Name: tool.SearchContextToolName, Parameters: tool.NewSearchContextTool(nil).InputSchema()}}
				return init, nil
			}, func(context.Context, agent.AgentConfig, engine.ToolCall, *tool.UseContext) engine.ToolResult {
				tools.Add(1)
				return engine.ToolResult{Content: tool.ErrorResult("context escaped worker"), IsError: true}
			}, nil, nil)
			runner.readMemory = func(ctx context.Context, actual agent.AgentConfig, req tool.MemoryReadRequest) (tool.MemoryReadResult, error) {
				reads.Add(1)
				if req.SessionID != string(cfg.ID) || req.WorkDir != cfg.ProjectDir || actual.RunID != cfg.RunID {
					t.Error("memory request scope was not host-bound")
				}
				return application.readWorkerMemory(ctx, actual, req)
			}
			result := runner.RunSession(t.Context(), agent.SessionRequest{Config: cfg, Save: func(agent.Checkpoint) error { return nil }})
			if result.Error != "" || result.Output != "memory complete" || tools.Load() != 0 {
				t.Fatalf("result=%+v hostTools=%d", result, tools.Load())
			}
			wantReads := int32(2)
			if mode == "disabled" {
				wantReads = 0
			}
			if reads.Load() != wantReads {
				t.Fatalf("reads=%d want=%d", reads.Load(), wantReads)
			}
		})
	}
}

func TestWorkerMemoryRequestScope(t *testing.T) {
	cfg := workerAgent(t)
	cfg.ProjectDir = t.TempDir()
	original := tool.MemoryReadRequest{SessionID: string(cfg.ID), WorkDir: cfg.WorkDir, ID: "entry-id", Scope: "session", Query: "query", Kind: "fact", Limit: 7}
	for _, field := range []string{"session", "project", "agent", "run", "role"} {
		t.Run(field, func(t *testing.T) {
			bad, changed := original, cfg
			switch field {
			case "session":
				bad.SessionID = cfg.ParentSessionID
			case "project":
				bad.WorkDir = cfg.ProjectDir
			case "agent":
				changed.ID = ""
			case "run":
				changed.RunID = ""
			case "role":
				changed.Role = agent.AgentRoleMain
			}
			if _, err := workerMemoryRequest(changed, bad); err == nil {
				t.Fatal("forged memory scope accepted")
			}
		})
	}
	bounded, err := workerMemoryRequest(cfg, original)
	if err != nil || bounded.WorkDir != cfg.ProjectDir || bounded.SessionID != string(cfg.ID) || bounded.ID != original.ID || bounded.Scope != original.Scope || bounded.Limit != 7 {
		t.Fatalf("bounded=%+v err=%v", bounded, err)
	}
}

func TestWorkerMemoryHostDenials(t *testing.T) {
	application := newMemoryWriterApp(t)
	application.Tools = tool.NewRegistry()
	application.Tools.Register(tool.NewSearchContextTool(application))
	application.Permissions = permission.NewServiceWithConfig(application.Config.Permissions)
	cfg := workerAgent(t)
	req := tool.MemoryReadRequest{SessionID: string(cfg.ID), WorkDir: cfg.ProjectDir}
	for _, mode := range []string{"allowlist", "role", "disabled", "permission", "cancelled", "session", "project"} {
		t.Run(mode, func(t *testing.T) {
			child := cfg
			request := req
			application.Config.Memory.Enabled = true
			application.Permissions.AllowTool(tool.SearchContextToolName)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch mode {
			case "allowlist":
				child.AllowedTools = []string{tool.ViewToolName}
			case "role":
				child.AgentType = "role-that-does-not-exist"
			case "disabled":
				application.Config.Memory.Enabled = false
			case "permission":
				application.Permissions.DenyTool(tool.SearchContextToolName)
			case "cancelled":
				cancel()
			case "session":
				request.SessionID = cfg.ParentSessionID
			case "project":
				request.WorkDir = t.TempDir()
			}
			if _, err := application.readWorkerMemory(ctx, child, request); err == nil {
				t.Fatalf("%s memory read accepted", mode)
			}
		})
	}
}

func TestWorkerMemoryHostPreservesSessionConsent(t *testing.T) {
	application := newMemoryWriterApp(t)
	application.Tools = tool.NewRegistry()
	application.Tools.Register(tool.NewSearchContextTool(application))
	application.Sessions = session.NewManager(session.NewFileStore(t.TempDir()), "main")
	cfg := workerAgent(t)
	cfg.ProjectDir = application.Config.WorkDir
	write := func(text, scope, sessionID, workDir string) string {
		t.Helper()
		result, err := application.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: text, Kind: "fact", Scope: scope, SessionID: sessionID, WorkDir: workDir})
		if err != nil {
			t.Fatal(err)
		}
		return result.ID
	}
	own := write("own worker session", "session", string(cfg.ID), cfg.ProjectDir)
	parent := write("parent private session", "session", cfg.ParentSessionID, cfg.ProjectDir)
	other := write("other session project fact", "project", "other-session", cfg.ProjectDir)
	foreign := write("foreign project private fact", "project", string(cfg.ID), t.TempDir())
	bounded, err := workerMemoryRequest(cfg, tool.MemoryReadRequest{SessionID: string(cfg.ID), WorkDir: cfg.WorkDir})
	if err != nil {
		t.Fatal(err)
	}
	current, err := application.Sessions.LoadOrCreate(t.Context(), session.SessionID(cfg.ID), cfg.ProjectDir, application.Config.Model)
	if err != nil {
		t.Fatal(err)
	}
	for _, consent := range []bool{false, true} {
		current.Metadata.CrossSessionMemory = &consent
		if err := application.Sessions.Save(t.Context(), current); err != nil {
			t.Fatal(err)
		}
		result, err := application.readWorkerMemory(t.Context(), cfg, bounded)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]tool.MemoryEntry{}
		for _, entry := range result.Entries {
			seen[entry.ID] = entry
		}
		if _, ok := seen[own]; !ok {
			t.Fatal("own session memory missing")
		}
		if _, ok := seen[parent]; ok {
			t.Fatal("parent session memory leaked")
		}
		if _, ok := seen[foreign]; ok {
			t.Fatal("other project memory leaked")
		}
		entry, present := seen[other]
		if present != consent || (present && !entry.OtherSession) || result.CrossSessionAllowed != consent {
			t.Fatalf("consent=%v result=%+v", consent, result)
		}
		for _, id := range []string{parent, foreign} {
			request := bounded
			request.ID = id
			exact, err := application.readWorkerMemory(t.Context(), cfg, request)
			if err != nil || len(exact.Entries) != 0 {
				t.Fatalf("unauthorized id=%s result=%+v err=%v", id, exact, err)
			}
		}
	}
}
