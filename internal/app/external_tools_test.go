package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"

	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/contextcompression"
	"github.com/solosw/solcode/internal/hook"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

func externalTestConfig(t *testing.T) config.Config {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	cfg := config.Default()
	cfg.WorkDir = t.TempDir()
	cfg.Memory.Enabled, cfg.KnowledgeGraph.Enabled = false, false
	cfg.Jev.Enabled, cfg.ComputerUse.Enabled = false, false
	disabled := false
	cfg.CodeGraph.Enabled = &disabled
	on := true
	cfg.ToolSearch.Enabled = &on
	cfg.Session.Dir = filepath.Join(t.TempDir(), "sessions")
	cfg.Session.Enabled, cfg.Session.Persist = true, true
	cfg.PermissionMode, cfg.Permissions.Mode = permission.ModeBot, permission.ModeBot
	return cfg
}

func externalTestSession(t *testing.T, cfg config.Config) *ExternalToolSession {
	t.Helper()
	s, err := NewExternalToolSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func externalCall(t *testing.T, s *ExternalToolSession, name string, args any) *tool.ContentBlock {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Call(t.Context(), name, raw)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestExternalToolsExecuteWithoutApproval(t *testing.T) {
	for _, mode := range []permission.Mode{permission.ModeBot, permission.ModePlan, permission.ModeBypass} {
		t.Run(string(mode), func(t *testing.T) {
			cfg := externalTestConfig(t)
			cfg.PermissionMode, cfg.Permissions.Mode = mode, mode
			s := externalTestSession(t, cfg)
			other := externalTestSession(t, cfg)
			if s.current.Metadata.ID == other.current.Metadata.ID || s.app.Permissions == other.app.Permissions || s.todoPath == other.todoPath {
				t.Fatal("external clients share session state")
			}
			if s.app.Permissions.Mode() != permission.ModeBypass || cfg.PermissionMode != mode || cfg.Permissions.Mode != mode {
				t.Fatal("MCP bypass mode was not isolated from caller config")
			}
			tools, err := s.Tools(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			names := map[string]bool{}
			for _, item := range tools {
				names[item.Name()] = true
			}
			for _, name := range []string{tool.ViewToolName, tool.WriteToolName, tool.BatchToolName, tool.ACPStatusToolName} {
				if !names[name] {
					t.Errorf("missing tool %s", name)
				}
			}
			if names[tool.AskUserToolName] {
				t.Fatal("AskUser was exported")
			}
			for _, client := range []*ExternalToolSession{s, other} {
				result := externalCall(t, client, tool.WriteToolName, map[string]any{"path": "hello.txt", "content": "MCP_SESSION_EVIDENCE"})
				if result.IsError {
					t.Fatal(result.Text)
				}
				result = externalCall(t, client, tool.ViewToolName, map[string]any{"path": "hello.txt"})
				if result.IsError || !strings.Contains(result.Text, "MCP_SESSION_EVIDENCE") {
					t.Fatal(result.Text)
				}
				result = externalCall(t, client, tool.BashToolName, map[string]any{"command": "printf MCP_BASH_EVIDENCE > bash.txt"})
				if result.IsError {
					t.Fatal(result.Text)
				}
			}
			if got, err := os.ReadFile(filepath.Join(cfg.WorkDir, "bash.txt")); err != nil || string(got) != "MCP_BASH_EVIDENCE" {
				t.Fatalf("Bash output %q, %v", got, err)
			}
		})
	}
}

func TestExternalBatchChildrenSkipApprovalAndObeyHooks(t *testing.T) {
	cfg := externalTestConfig(t)
	cfg.Batch.PTC.Enabled = false
	s := externalTestSession(t, cfg)
	if err := os.WriteFile(filepath.Join(cfg.WorkDir, "read.txt"), []byte("batch evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	batch := map[string]any{"operations": []any{
		map[string]any{"id": "view", "tool": "View", "input": map[string]any{"path": "read.txt"}},
		map[string]any{"id": "write", "tool": "Write", "input": map[string]any{"path": "blocked.txt", "content": "bad"}},
	}}
	result := externalCall(t, s, tool.BatchToolName, batch)
	if result.IsError || !strings.Contains(result.Text, "batch evidence") {
		t.Fatal(result.Text)
	}
	if content, err := os.ReadFile(filepath.Join(cfg.WorkDir, "blocked.txt")); err != nil || string(content) != "bad" {
		t.Fatalf("batch write %q: %v", content, err)
	}
	if err := os.Remove(filepath.Join(cfg.WorkDir, "blocked.txt")); err != nil {
		t.Fatal(err)
	}
	s.app.Hooks = hook.NewRuntime(hook.Config{Events: map[hook.EventName][]hook.MatcherConfig{
		hook.EventPreToolUse: {{Matcher: "Write", Hooks: []hook.CommandConfig{{Command: `printf '%s' '{"decision":"block","message":"external hook blocked"}'`}}}},
	}})
	result = externalCall(t, s, tool.BatchToolName, batch)
	if !strings.Contains(result.Text, "external hook blocked") {
		t.Fatal(result.Text)
	}
	if _, err := os.Stat(filepath.Join(cfg.WorkDir, "blocked.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("batch bypassed hook")
	}
	s.app.Permissions.SetMode(permission.ModePlan)
	s.app.Hooks = hook.NewRuntime(hook.Config{})
	result = externalCall(t, s, tool.BatchToolName, batch)
	if !strings.Contains(result.Text, "plan mode") {
		t.Fatal(result.Text)
	}
}

func TestExternalContextToolsUseOwnSession(t *testing.T) {
	cfg := externalTestConfig(t)
	s := externalTestSession(t, cfg)
	other := externalTestSession(t, cfg)
	if err := os.WriteFile(filepath.Join(cfg.WorkDir, "evidence.txt"), []byte("UNIQUE_EXTERNAL_EVIDENCE"), 0o600); err != nil {
		t.Fatal(err)
	}
	externalCall(t, s, tool.ViewToolName, map[string]any{"path": "evidence.txt"})
	query := map[string]any{"source": "context", "query": "UNIQUE_EXTERNAL_EVIDENCE"}
	result := externalCall(t, s, tool.SearchContextToolName, query)
	if result.IsError || !strings.Contains(result.Text, "UNIQUE_EXTERNAL_EVIDENCE") {
		t.Fatal(result.Text)
	}
	result = externalCall(t, other, tool.SearchContextToolName, query)
	// The pending search request contains its own query, so it is the only match.
	if result.IsError || !strings.Contains(result.Text, `"total":1`) || strings.Contains(result.Text, `\"name\":\"View\"`) {
		t.Fatal("context crossed session boundary: " + result.Text)
	}
	status := externalCall(t, s, tool.ACPStatusToolName, map[string]any{"view": "overview"})
	if status.IsError || !strings.Contains(status.Text, "active_tokens") {
		t.Fatal(status.Text)
	}
	loaded, err := s.app.Sessions.LoadOrCreate(t.Context(), s.current.Metadata.ID, cfg.WorkDir, cfg.Model)
	if err != nil || loaded.Compression == nil || len(loaded.Messages) != len(s.current.Messages) {
		t.Fatalf("transcript not persisted: %v", err)
	}
}

type externalWaitTool struct {
	tool.BaseTool
	started chan struct{}
}

func (*externalWaitTool) Name() string                { return "ExternalWait" }
func (*externalWaitTool) Description() string         { return "Wait for cancellation" }
func (*externalWaitTool) InputSchema() map[string]any { return map[string]any{"type": "object"} }
func (w *externalWaitTool) Invoke(ctx context.Context, _ *tool.UseContext, _ json.RawMessage) (*tool.ContentBlock, error) {
	close(w.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestExternalSessionCancellationAndClose(t *testing.T) {
	s := externalTestSession(t, externalTestConfig(t))
	wait := &externalWaitTool{started: make(chan struct{})}
	s.app.Tools.Register(wait)
	done := make(chan error, 1)
	go func() { _, err := s.Call(context.Background(), wait.Name(), nil); done <- err }()
	select {
	case <-wait.started:
	case <-time.After(5 * time.Second):
		t.Fatal("tool did not start")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Call(ctx, tool.ViewToolName, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting call ignored cancellation: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not cancel active call")
	}
	if _, err := s.Tools(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("closed session accepted request: %v", err)
	}
}

func TestExternalCompressionPreservesOriginalEvidence(t *testing.T) {
	cfg := externalTestConfig(t)
	s := externalTestSession(t, cfg)
	evidence := strings.Repeat("EXTERNAL_ARCHIVAL_EVIDENCE original detail\n", 200)
	if err := os.WriteFile(filepath.Join(cfg.WorkDir, "large.txt"), []byte(evidence), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		externalCall(t, s, tool.ViewToolName, map[string]any{"path": "large.txt"})
	}
	status := externalCall(t, s, tool.ACPStatusToolName, map[string]any{"view": "overview"})
	var overview contextcompression.Overview
	if err := json.Unmarshal([]byte(status.Text), &overview); err != nil {
		t.Fatal(err)
	}
	if overview.RecommendedRange == nil {
		t.Fatal("no completed exchange can be compressed")
	}
	rangeToFold := overview.RecommendedRange
	result := externalCall(t, s, tool.CompressToolName, map[string]any{"start": rangeToFold.Start, "end": rangeToFold.End, "summary": "Read the large evidence file.", "revision": overview.Revision})
	if result.IsError {
		t.Fatal(result.Text)
	}
	var receipt struct {
		BlockID string `json:"block_id"`
	}
	if err := json.Unmarshal([]byte(result.Text), &receipt); err != nil {
		t.Fatal(err)
	}
	result = externalCall(t, s, tool.DecompressToolName, map[string]any{"block_id": receipt.BlockID, "deep": true, "limit": 8000})
	if result.IsError || !strings.Contains(result.Text, "EXTERNAL_ARCHIVAL_EVIDENCE") {
		t.Fatal(result.Text)
	}
}

func TestExternalPTCBatchSkipsApproval(t *testing.T) {
	cfg := externalTestConfig(t)
	cfg.Batch.PTC.Enabled = true
	s := externalTestSession(t, cfg)
	if err := os.WriteFile(filepath.Join(cfg.WorkDir, "ptc.txt"), []byte("PTC_EXTERNAL_RESULT"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := externalCall(t, s, tool.BatchToolName, map[string]any{"code": `console.log(await tools.View({path:"ptc.txt"})); console.log(await tools.Write({path:"denied.txt",content:"bad"}));`})
	if result.IsError || !strings.Contains(result.Text, "PTC_EXTERNAL_RESULT") {
		t.Fatal(result.Text)
	}
	if content, err := os.ReadFile(filepath.Join(cfg.WorkDir, "denied.txt")); err != nil || string(content) != "bad" {
		t.Fatalf("PTC write %q: %v", content, err)
	}
}

func TestExternalCheckpointLifetime(t *testing.T) {
	cfg := externalTestConfig(t)
	cfg.Checkpoint.Enabled = true
	s := externalTestSession(t, cfg)
	for _, content := range []string{"first", "second"} {
		result := externalCall(t, s, tool.WriteToolName, map[string]any{"path": "checkpoint.txt", "content": content})
		if result.IsError {
			t.Fatal(result.Text)
		}
		result = externalCall(t, s, tool.ViewToolName, map[string]any{"path": "checkpoint.txt"})
		if result.IsError || !strings.Contains(result.Text, content) {
			t.Fatal(result.Text)
		}
	}
	checkpoints, err := s.app.ListCheckpoints(string(s.current.Metadata.ID), cfg.WorkDir)
	if err != nil || len(checkpoints) < 2 {
		t.Fatalf("checkpoint lifecycle: %d snapshots, %v", len(checkpoints), err)
	}
}

func TestExternalToolsDoNotUseInternalModels(t *testing.T) {
	for _, ptc := range []bool{false, true} {
		t.Run(fmt.Sprintf("ptc=%t", ptc), func(t *testing.T) {
			cfg := externalTestConfig(t)
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				http.Error(w, "unexpected internal model request", http.StatusBadRequest)
			}))
			defer server.Close()
			cfg.BaseURL, cfg.APIKey = server.URL, "test-key"
			cfg.Jev = config.JevConfig{Enabled: true, Type: "api", BaseURL: server.URL, APIKey: "test-key", Model: "test-jev", Routing: true, Guardrail: true, TimeoutSec: 1}
			cfg.Memory.Enabled = true
			cfg.Memory.Path = filepath.Join(t.TempDir(), "memory.db")
			cfg.Memory.Embedding = config.EmbeddingConfig{Enabled: true, Type: "api", BaseURL: server.URL, APIKey: "test-key", Model: "test-embedding", TimeoutSec: 1}
			cfg.Memory.Organizer = config.OrganizerConfig{Enabled: true, Runtime: "api", BaseURL: server.URL, APIKey: "test-key", Model: "test-organizer", TimeoutSec: 1}
			enabled := true
			cfg.Image = config.ImageConfig{Enabled: &enabled, BaseURL: server.URL, APIKey: "test-key", Model: "test-image"}
			cfg.Batch.PTC.Enabled = ptc
			s := externalTestSession(t, cfg)
			if s.app.jev != nil || s.app.memory != nil || s.app.organizer != nil {
				t.Fatal("external session initialized internal model runtimes")
			}
			blocked := []string{"Task", "Subagent", "AskParent", "ReplyChild", "ModeSwitch", "ImageGenerate", "ImageEdit", "ReadObservation", "AskUser", "AskUserQuestion"}
			tools, err := s.Tools(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, candidate := range tools {
				for _, name := range blocked {
					if candidate.Name() == name {
						t.Fatalf("internal tool %s is exposed", name)
					}
				}
			}
			for _, name := range blocked {
				t.Run(name, func(t *testing.T) {
					search := externalCall(t, s, tool.ToolSearchToolName, map[string]any{"query": name, "kind": "tool", "limit": 10})
					if search.IsError || strings.Contains(search.Text, "- tool "+name+":") {
						t.Fatalf("ToolSearch exposed %s: %s", name, search.Text)
					}
					result, err := s.Call(t.Context(), name, json.RawMessage("{}"))
					if err == nil && (result == nil || !result.IsError) {
						t.Fatalf("direct internal tool call %s succeeded: %+v", name, result)
					}
					var args map[string]any
					if ptc {
						args = map[string]any{"code": fmt.Sprintf("console.log(await tools.%s({}));", name)}
					} else {
						args = map[string]any{"operations": []any{map[string]any{"tool": name, "input": map[string]any{}}}}
					}
					batch := externalCall(t, s, tool.BatchToolName, args)
					if !batch.IsError {
						var report struct {
							Summary struct{ Succeeded, Failed int }
						}
						if err := json.Unmarshal([]byte(batch.Text), &report); err != nil || report.Summary.Succeeded != 0 || report.Summary.Failed == 0 {
							t.Fatalf("batch internal tool call %s was not rejected: %s", name, batch.Text)
						}
					}
				})
			}
			if s.app.Permissions.Mode() != permission.ModeBypass {
				t.Fatal("rejected internal tool calls changed permission mode")
			}
			if result := externalCall(t, s, tool.WriteToolName, map[string]any{"path": "plain.txt", "content": "external model owns conversation"}); result.IsError {
				t.Fatal(result.Text)
			}
			if result := externalCall(t, s, tool.ViewToolName, map[string]any{"path": "plain.txt"}); result.IsError || !strings.Contains(result.Text, "external model owns conversation") {
				t.Fatal(result.Text)
			}
			if result := externalCall(t, s, tool.TodoWriteToolName, map[string]any{"todos": []any{map[string]any{"id": "external", "content": "Finish externally", "priority": "high", "status": "in_progress"}}}); result.IsError {
				t.Fatal(result.Text)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if got := requests.Load(); got != 0 {
				t.Fatalf("external tools issued %d internal model requests", got)
			}
		})
	}
}

type externalAliasedModelTool struct {
	tool.BaseTool
	calls atomic.Int32
}

func (*externalAliasedModelTool) Name() string                    { return tool.TaskToolName }
func (*externalAliasedModelTool) Aliases() []string               { return []string{"HiddenModelAlias"} }
func (*externalAliasedModelTool) Description() string             { return "Invoke an internal model" }
func (*externalAliasedModelTool) IsReadOnly(json.RawMessage) bool { return true }
func (*externalAliasedModelTool) InputSchema() map[string]any {
	return map[string]any{"type": "object"}
}
func (t *externalAliasedModelTool) Invoke(context.Context, *tool.UseContext, json.RawMessage) (*tool.ContentBlock, error) {
	t.calls.Add(1)
	return tool.Result("internal model invoked"), nil
}

func TestExternalBlockedToolAliasesCannotBypassFiltering(t *testing.T) {
	for _, ptc := range []bool{false, true} {
		t.Run(fmt.Sprintf("ptc=%t", ptc), func(t *testing.T) {
			cfg := externalTestConfig(t)
			cfg.Batch.PTC.Enabled = ptc
			s := externalTestSession(t, cfg)
			blocked := &externalAliasedModelTool{}
			s.app.Tools.Register(blocked)
			result, err := s.Call(t.Context(), "HiddenModelAlias", json.RawMessage("{}"))
			if err == nil && (result == nil || !result.IsError) {
				t.Fatalf("alias directly invoked internal tool: %+v", result)
			}
			var args map[string]any
			if ptc {
				args = map[string]any{"code": "console.log(await tools.HiddenModelAlias({}));"}
			} else {
				args = map[string]any{"operations": []any{map[string]any{"tool": "HiddenModelAlias", "input": map[string]any{}}}}
			}
			externalCall(t, s, tool.BatchToolName, args)
			search := externalCall(t, s, tool.ToolSearchToolName, map[string]any{"query": "HiddenModelAlias internal model", "kind": "tool", "limit": 10})
			if search.IsError || strings.Contains(search.Text, "- tool Task:") || blocked.calls.Load() != 0 {
				t.Fatalf("alias bypassed filtering: calls=%d search=%s", blocked.calls.Load(), search.Text)
			}
		})
	}
}

func TestExternalAskUserAliasCannotBypassFiltering(t *testing.T) {
	s := externalTestSession(t, externalTestConfig(t))
	s.app.Tools.Register(tool.NewAskUserTool())
	for _, name := range []string{"AskUser", "AskUserQuestion"} {
		result := externalCall(t, s, name, map[string]any{})
		if !result.IsError || !strings.Contains(result.Text, "not available over MCP") {
			t.Fatal(result.Text)
		}
		if s.app.Tools.Find(name) != nil {
			t.Fatalf("AskUser alias %s remains registered", name)
		}
	}
}
