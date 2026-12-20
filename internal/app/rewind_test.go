package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/tool"
)

func TestRewindCodeRestoresFilesWithoutTouchingSessionMessages(t *testing.T) {
	work := t.TempDir()
	sessionDir := t.TempDir()
	a := &App{Config: config.Config{
		WorkDir: work,
		Session: config.SessionConfig{Dir: sessionDir, DefaultSession: "main"},
	}}

	original := "v1"
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	endFirst, err := a.beginCheckpointTurn("main", work, "first")
	if err != nil {
		t.Fatal(err)
	}
	defer endFirst()
	content := original
	a.captureCheckpoint(filepath.Join(work, "a.txt"), &content)
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}

	endCreate, err := a.beginCheckpointTurn("main", work, "create")
	if err != nil {
		t.Fatal(err)
	}
	defer endCreate()
	a.captureCheckpoint(filepath.Join(work, "b.txt"), nil)
	if err := os.WriteFile(filepath.Join(work, "b.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := a.RewindCode("main", work, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Restored) != 1 || result.Restored[0] != "a.txt" {
		t.Fatalf("restored = %#v", result.Restored)
	}
	if len(result.Deleted) != 1 || result.Deleted[0] != "b.txt" {
		t.Fatalf("deleted = %#v", result.Deleted)
	}
	got, err := os.ReadFile(filepath.Join(work, "a.txt"))
	if err != nil || string(got) != original {
		t.Fatalf("a.txt = %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(work, "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("b.txt should be gone, err=%v", err)
	}
}

func TestRewindCodeByName(t *testing.T) {
	work := t.TempDir()
	sessionDir := t.TempDir()
	a := &App{Config: config.Config{
		WorkDir: work,
		Session: config.SessionConfig{Dir: sessionDir, DefaultSession: "main"},
	}}

	original := "v1"
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	endFirst, err := a.beginCheckpointTurn("main", work, "first")
	if err != nil {
		t.Fatal(err)
	}
	defer endFirst()
	content := original
	a.captureCheckpoint(filepath.Join(work, "a.txt"), &content)
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.NameCheckpoint("main", work, -1, "safe"); err != nil {
		t.Fatal(err)
	}

	endCreate, err := a.beginCheckpointTurn("main", work, "create")
	if err != nil {
		t.Fatal(err)
	}
	defer endCreate()
	a.captureCheckpoint(filepath.Join(work, "b.txt"), nil)
	if err := os.WriteFile(filepath.Join(work, "b.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	result, turn, err := a.RewindCodeByName("main", work, "safe")
	if err != nil {
		t.Fatal(err)
	}
	if turn != 0 {
		t.Fatalf("turn = %d", turn)
	}
	if len(result.Restored) != 1 || result.Restored[0] != "a.txt" {
		t.Fatalf("restored = %#v", result.Restored)
	}
	got, err := os.ReadFile(filepath.Join(work, "a.txt"))
	if err != nil || string(got) != original {
		t.Fatalf("a.txt = %q err=%v", got, err)
	}
}

func TestRewindDiskBaselineWithEditAndBash(t *testing.T) {
	work := t.TempDir()
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
	for path, content := range map[string]string{"a.txt": "original", "deleted.txt": "gone", "unchanged.txt": "same"} {
		if err := os.WriteFile(filepath.Join(work, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	end, err := a.beginCheckpointTurn("main", work, "mixed edit and shell")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	for _, fp := range a.fingerprintBaseline() {
		if fp.Content != nil {
			t.Fatal("disk baseline retains original file contents")
		}
	}
	reg := tool.NewRegistry()
	reg.Register(tool.NewBashTool(), tool.NewEditTool())
	x := engine.NewToolExecutor(reg, nil)
	uctx := &tool.UseContext{
		WorkDir: work, CaptureCheckpoint: a.captureCheckpoint,
		CaptureBaselineCheckpoint: a.captureBaselineCheckpoint,
		UncaptureCheckpoint:       a.uncaptureCheckpoint, ListCheckpointPaths: a.listCheckpointPaths,
		FingerprintBaseline: a.fingerprintBaseline(),
	}
	run := func(name string, params map[string]any) {
		t.Helper()
		input, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		result := x.Execute(t.Context(), engine.ToolCall{Name: name, Input: input}, engine.ToolEnv{UseContext: uctx})
		if result.IsError {
			t.Fatalf("%s failed: %+v", name, result.Content)
		}
	}
	run(tool.EditToolName, map[string]any{"path": "a.txt", "old_string": "original", "new_string": "edited"})
	run(tool.BashToolName, map[string]any{"command": "printf shell > a.txt; rm deleted.txt; printf tmp > temp.txt; printf new > new.txt"})
	run(tool.BashToolName, map[string]any{"command": "rm temp.txt"})
	files := strings.Join(a.listCheckpointPaths(), ",")
	if files != "a.txt,deleted.txt,new.txt" {
		t.Fatalf("captured=%s", files)
	}
	end()
	if a.fingerprintBaseline() != nil {
		t.Fatal("completed turn retains baseline map")
	}
	result, err := a.RewindCode("main", work, 0)
	if err != nil || len(result.Errors) != 0 {
		t.Fatalf("rewind=%+v err=%v", result, err)
	}
	for path, want := range map[string]string{"a.txt": "original", "deleted.txt": "gone", "unchanged.txt": "same"} {
		got, err := os.ReadFile(filepath.Join(work, path))
		if err != nil || string(got) != want {
			t.Fatalf("%s=%q err=%v", path, got, err)
		}
	}
	for _, path := range []string{"new.txt", "temp.txt"} {
		if _, err := os.Stat(filepath.Join(work, path)); !os.IsNotExist(err) {
			t.Fatalf("%s remains after rewind: %v", path, err)
		}
	}
}

func TestDiskBaselineCaptureRecoveryPrefersTurnStartOverLive(t *testing.T) {
	work := t.TempDir()
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
	path := filepath.Join(work, "a.txt")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	end, err := a.beginCheckpointTurn("main", work, "recover capture")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	uctx := &tool.UseContext{WorkDir: work}
	a.bindCheckpoint(uctx)
	files := filepath.Join(a.ckpt.store.Root(), "turns", "0000", "files")
	if err := os.Remove(files); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files, []byte("unavailable"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	reg.Register(tool.NewBashTool(), tool.NewEditTool())
	x := engine.NewToolExecutor(reg, nil)
	result := x.Execute(t.Context(), engine.ToolCall{Name: tool.BashToolName, Input: json.RawMessage(`{"command":"printf shell > a.txt"}`)}, engine.ToolEnv{UseContext: uctx})
	if !result.IsError {
		t.Fatal("failed baseline promotion succeeded")
	}
	blocked := x.Execute(t.Context(), engine.ToolCall{Name: tool.EditToolName, Input: json.RawMessage(`{"path":"a.txt","old_string":"shell","new_string":"edited"}`)}, engine.ToolEnv{UseContext: uctx})
	if !blocked.IsError {
		t.Fatal("Edit continued after baseline save failure")
	}
	live, err := os.ReadFile(path)
	if err != nil || string(live) != "shell" {
		t.Fatalf("live=%q err=%v", live, err)
	}
	if err := os.Remove(files); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(files, 0o700); err != nil {
		t.Fatal(err)
	}
	result = x.Execute(t.Context(), engine.ToolCall{Name: tool.EditToolName, Input: json.RawMessage(`{"path":"a.txt","old_string":"shell","new_string":"edited"}`)}, engine.ToolEnv{UseContext: uctx})
	if result.IsError {
		t.Fatalf("recovered Edit failed: %+v", result.Content)
	}
	end()
	if _, err := a.RewindCode("main", work, 0); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "original" {
		t.Fatalf("undo=%q err=%v", got, err)
	}
}

func TestDiskBaselineCaptureRecoveryKeepsNewFileMissing(t *testing.T) {
	work := t.TempDir()
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
	end, err := a.beginCheckpointTurn("main", work, "new file recovery")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	uctx := &tool.UseContext{WorkDir: work}
	a.bindCheckpoint(uctx)
	files := filepath.Join(a.ckpt.store.Root(), "turns", "0000", "files")
	if err := os.Remove(files); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files, []byte("unavailable"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	reg.Register(tool.NewBashTool(), tool.NewEditTool())
	x := engine.NewToolExecutor(reg, nil)
	result := x.Execute(t.Context(), engine.ToolCall{Name: tool.BashToolName, Input: json.RawMessage(`{"command":"printf shell > new.txt"}`)}, engine.ToolEnv{UseContext: uctx})
	if !result.IsError {
		t.Fatal("failed capture succeeded")
	}
	if err := os.Remove(files); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(files, 0o700); err != nil {
		t.Fatal(err)
	}
	result = x.Execute(t.Context(), engine.ToolCall{Name: tool.EditToolName, Input: json.RawMessage(`{"path":"new.txt","old_string":"shell","new_string":"edited"}`)}, engine.ToolEnv{UseContext: uctx})
	if result.IsError {
		t.Fatalf("recovered Edit failed: %+v", result.Content)
	}
	end()
	if restored, err := a.RewindCode("main", work, 0); err != nil || len(restored.Errors) != 0 {
		t.Fatalf("undo=%+v err=%v", restored, err)
	}
	if _, err := os.Stat(filepath.Join(work, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("new file survived undo: %v", err)
	}
}

func TestDiskBaselineUnknownPathsAreNeverCapturedAsMissing(t *testing.T) {
	work := t.TempDir()
	if err := os.Mkdir(filepath.Join(work, "node_modules"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "node_modules", "old.txt"), []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "binary.txt"), []byte{0, 1}, 0o600); err != nil {
		t.Fatal(err)
	}
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
	end, err := a.beginCheckpointTurn("main", work, "unknown originals")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	uctx := &tool.UseContext{WorkDir: work}
	a.bindCheckpoint(uctx)
	a.ckpt.unavailable["failed.txt"] = true
	for _, path := range []string{"failed.txt"} {
		live := "live content"
		if err := uctx.PrepareCheckpoint(filepath.Join(work, path), &live); err == nil {
			t.Fatalf("unknown original accepted: %s", path)
		}
	}
	a.ckpt.unavailable["."] = true
	if err := uctx.PrepareCheckpoint(filepath.Join(work, "not-scanned.txt"), nil); err == nil {
		t.Fatal("scan limit was treated as missing")
	}
	if files := a.listCheckpointPaths(); len(files) != 0 {
		t.Fatalf("unknown files captured: %v", files)
	}
}

func TestDiskBaselineExplicitHiddenEditsKeepUndo(t *testing.T) {
	work := t.TempDir()
	originals := map[string]string{".gitignore": "original", ".github/workflows/ci.yml": "original", ".config/settings.json": "original"}
	for path, body := range originals {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(work, path)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, path), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
	end, err := a.beginCheckpointTurn("main", work, "hidden config edits")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	uctx := &tool.UseContext{WorkDir: work}
	a.bindCheckpoint(uctx)
	reg := tool.NewRegistry()
	reg.Register(tool.NewEditTool(), tool.NewWriteTool(), tool.NewBashTool())
	x := engine.NewToolExecutor(reg, nil)
	for _, path := range []string{".gitignore", ".github/workflows/ci.yml"} {
		input, _ := json.Marshal(map[string]any{"path": path, "old_string": "original", "new_string": "edited"})
		result := x.Execute(t.Context(), engine.ToolCall{Name: tool.EditToolName, Input: input}, engine.ToolEnv{UseContext: uctx})
		if result.IsError {
			t.Fatalf("Edit %s: %+v", path, result.Content)
		}
	}
	for _, path := range []string{".config/settings.json", ".github/workflows/new.yml"} {
		input, _ := json.Marshal(map[string]any{"path": path, "content": "written"})
		result := x.Execute(t.Context(), engine.ToolCall{Name: tool.WriteToolName, Input: input}, engine.ToolEnv{UseContext: uctx})
		if result.IsError {
			t.Fatalf("Write %s: %+v", path, result.Content)
		}
	}
	// Unrelated Bash must not drop explicitly captured paths absent from its fingerprints.
	result := x.Execute(t.Context(), engine.ToolCall{Name: tool.BashToolName, Input: json.RawMessage(`{"command":"true"}`)}, engine.ToolEnv{UseContext: uctx})
	if result.IsError {
		t.Fatalf("Bash: %+v", result.Content)
	}
	// The existing Store filter excludes .vscode, but must not block its Write.
	input, _ := json.Marshal(map[string]any{"path": ".vscode/settings.json", "content": "written"})
	result = x.Execute(t.Context(), engine.ToolCall{Name: tool.WriteToolName, Input: input}, engine.ToolEnv{UseContext: uctx})
	if result.IsError {
		t.Fatalf("Write .vscode: %+v", result.Content)
	}
	end()
	restored, err := a.RewindCode("main", work, 0)
	if err != nil || len(restored.Errors) != 0 {
		t.Fatalf("undo=%+v err=%v", restored, err)
	}
	for path, want := range originals {
		got, err := os.ReadFile(filepath.Join(work, path))
		if err != nil || string(got) != want {
			t.Fatalf("%s undo=%q err=%v", path, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(work, ".github/workflows/new.yml")); !os.IsNotExist(err) {
		t.Fatalf("new hidden file remains: %v", err)
	}
}

func TestDiskBaselineNewHiddenFilesSurviveBashUntilUndo(t *testing.T) {
	work := t.TempDir()
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
	end, err := a.beginCheckpointTurn("main", work, "create hidden files")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	uctx := &tool.UseContext{WorkDir: work}
	a.bindCheckpoint(uctx)
	reg := tool.NewRegistry()
	reg.Register(tool.NewWriteTool(), tool.NewBashTool())
	x := engine.NewToolExecutor(reg, nil)
	paths := []string{".gitignore", ".github/workflows/ci.yml"}
	for _, path := range paths {
		input, _ := json.Marshal(map[string]any{"path": path, "content": "created"})
		result := x.Execute(t.Context(), engine.ToolCall{Name: tool.WriteToolName, Input: input}, engine.ToolEnv{UseContext: uctx})
		if result.IsError {
			t.Fatalf("Write %s: %+v", path, result.Content)
		}
	}
	result := x.Execute(t.Context(), engine.ToolCall{Name: tool.BashToolName, Input: json.RawMessage(`{"command":"true"}`)}, engine.ToolEnv{UseContext: uctx})
	if result.IsError {
		t.Fatalf("Bash: %+v", result.Content)
	}
	if captured := a.listCheckpointPaths(); len(captured) != len(paths) {
		t.Fatalf("captures lost: %v", captured)
	}
	end()
	restored, err := a.RewindCode("main", work, 0)
	if err != nil || len(restored.Errors) != 0 || len(restored.Deleted) != len(paths) {
		t.Fatalf("undo=%+v err=%v", restored, err)
	}
	for _, path := range paths {
		if _, err := os.Stat(filepath.Join(work, path)); !os.IsNotExist(err) {
			t.Fatalf("%s survived undo: %v", path, err)
		}
	}
}

func TestDiskBaselineOutsideExplicitEditPreservesStoreBoundary(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outside, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
	end, err := a.beginCheckpointTurn("main", work, "outside edit")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	before := "original"
	if err := a.ckpt.store.Capture(outside, &before); err == nil {
		t.Fatal("store unexpectedly allows outside capture")
	}
	uctx := &tool.UseContext{WorkDir: work}
	a.bindCheckpoint(uctx)
	reg := tool.NewRegistry()
	reg.Register(tool.NewEditTool())
	input, _ := json.Marshal(map[string]any{"path": outside, "old_string": "original", "new_string": "edited"})
	result := engine.NewToolExecutor(reg, nil).Execute(t.Context(), engine.ToolCall{Name: tool.EditToolName, Input: input}, engine.ToolEnv{UseContext: uctx})
	if result.IsError {
		t.Fatalf("outside edit blocked: %+v", result.Content)
	}
	got, err := os.ReadFile(outside)
	if err != nil || string(got) != "edited" {
		t.Fatalf("outside=%q err=%v", got, err)
	}
	if paths := a.listCheckpointPaths(); len(paths) != 0 {
		t.Fatalf("store boundary expanded: %v", paths)
	}
}

func TestBotPrivateChildKeepsProjectCheckpointSeparate(t *testing.T) {
	work, private := t.TempDir(), t.TempDir()
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
	ctx, end, err := a.beginCheckpointRun(t.Context(), "session", work, "delegate")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	reg := tool.NewRegistry()
	reg.Register(tool.NewWriteTool(), tool.NewBashTool())
	eng := engine.NewEngine(engine.Config{Tools: reg, Permissions: permission.NewService(permission.ModeBot), BindCheckpoint: a.bindRunCheckpoint})
	cfg := agent.AgentConfig{ID: "child", RunID: "run", Role: agent.AgentRoleTask, AgentType: "worker", WorkDir: private, ProjectDir: work, WorkspaceMode: agent.WorkspaceEmpty}
	for _, call := range []engine.ToolCall{
		{Name: "Write", Input: json.RawMessage(`{"path":"child.txt","content":"private"}`)},
		{Name: "Bash", Input: json.RawMessage(`{"command":"printf done >> child.txt"}`)},
	} {
		if out := eng.ExecuteChildTool(ctx, cfg, call, nil); out.IsError {
			t.Fatalf("%s: %+v", call.Name, out.Content)
		}
	}
	if data, err := os.ReadFile(filepath.Join(private, "child.txt")); err != nil || string(data) != "privatedone" {
		t.Fatalf("private file: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(work, "child.txt")); !os.IsNotExist(err) {
		t.Fatalf("unexpected project change: %v", err)
	}
}

func TestDetachedRunKeepsParentCheckpointIdentity(t *testing.T) {
	for _, advance := range []bool{false, true} {
		t.Run(fmt.Sprintf("advance=%t", advance), func(t *testing.T) {
			work := t.TempDir()
			path := filepath.Join(work, "a.txt")
			if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
			parentCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			runCtx, endFirst, err := a.beginCheckpointRun(parentCtx, "parent-session", work, "first")
			if err != nil {
				t.Fatal(err)
			}
			defer endFirst()
			ready, proceed := make(chan struct{}), make(chan struct{})
			defer func() {
				select {
				case <-proceed:
				default:
					close(proceed)
				}
			}()
			calls := 0
			var toolError string
			client := compressionClientFunc(func(ctx context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
				calls++
				var raw string
				if calls == 1 {
					close(ready)
					select {
					case <-proceed:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					raw = `{"id":"call","type":"message","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"bash","name":"Bash","input":{"command":"printf child > a.txt"}}]}`
				} else {
					for _, message := range req.Messages {
						for _, block := range message.Content {
							if block.OfToolResult != nil && block.OfToolResult.IsError.Value {
								encoded, _ := json.Marshal(block.OfToolResult)
								toolError = string(encoded)
							}
						}
					}
					raw = `{"id":"done","type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"done"}]}`
				}
				var msg sdk.Message
				if err := json.Unmarshal([]byte(raw), &msg); err != nil {
					return nil, err
				}
				return &msg, nil
			})
			reg := tool.NewRegistry()
			reg.Register(tool.NewBashTool())
			runner := engine.NewEngine(engine.Config{Client: client, Tools: reg, ModelName: "chat", MaxTokens: 1024, MaxContextTokens: 200000, Permissions: permission.NewService(permission.ModeBypass), BindCheckpoint: a.bindRunCheckpoint})
			coordinator := agent.NewCoordinator(runner, nil)
			defer coordinator.Close()
			id, err := coordinator.Spawn(runCtx, agent.AgentConfig{ID: "detached-child", Role: agent.AgentRoleTask, ParentID: "parent", ParentSessionID: "parent-session", WorkDir: work, Prompt: "modify a.txt", AllowedTools: []string{tool.BashToolName}, MaxTurns: 3, Detached: true})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-ready:
			case <-time.After(10 * time.Second):
				t.Fatal("child did not start")
			}
			cancel()
			if advance {
				endFirst()
				endNext, err := a.beginCheckpointTurn("parent-session", work, "next")
				if err != nil {
					t.Fatal(err)
				}
				defer endNext()
			}
			close(proceed)
			waitCtx, stopWait := context.WithTimeout(t.Context(), 10*time.Second)
			defer stopWait()
			result, err := coordinator.Wait(waitCtx, id)
			if err != nil || result.Error != "" {
				t.Fatalf("child=%+v err=%v", result, err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if advance {
				if string(got) != "original" || !strings.Contains(toolError, "no longer active") {
					t.Fatalf("cross-turn mutation: file=%q error=%s", got, toolError)
				}
				if files := a.listCheckpointPaths(); len(files) != 0 {
					t.Fatalf("new turn contaminated: %v", files)
				}
			} else {
				if string(got) != "child" || toolError != "" {
					t.Fatalf("same-turn child: file=%q error=%s", got, toolError)
				}
				endFirst()
				if restored, err := a.RewindCode("parent-session", work, 0); err != nil || len(restored.Errors) != 0 {
					t.Fatalf("undo=%+v err=%v", restored, err)
				}
				got, err := os.ReadFile(path)
				if err != nil || string(got) != "original" {
					t.Fatalf("same-turn undo=%q err=%v", got, err)
				}
			}
		})
	}
}

func TestBoundCheckpointCallbacksRejectLaterTurnAndSession(t *testing.T) {
	for _, nextSession := range []string{"main", "other"} {
		t.Run(nextSession, func(t *testing.T) {
			work := t.TempDir()
			a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
			path := filepath.Join(work, "a.txt")
			if err := os.WriteFile(path, []byte("first"), 0o600); err != nil {
				t.Fatal(err)
			}
			endFirst, err := a.beginCheckpointTurn("main", work, "first")
			if err != nil {
				t.Fatal(err)
			}
			old := &tool.UseContext{WorkDir: work}
			a.bindCheckpoint(old)
			endFirst()
			if err := os.WriteFile(path, []byte("next"), 0o600); err != nil {
				t.Fatal(err)
			}
			endNext, err := a.beginCheckpointTurn(nextSession, work, "next")
			if err != nil {
				t.Fatal(err)
			}
			defer endNext()
			current := &tool.UseContext{WorkDir: work}
			a.bindCheckpoint(current)
			if err := current.CaptureBaselineCheckpoint(path, true); err != nil {
				t.Fatal(err)
			}
			if err := old.CaptureBaselineCheckpoint(path, true); err == nil {
				t.Fatal("old baseline callback accepted")
			}
			text := "late live data"
			if err := old.PrepareCheckpoint(path, &text); err == nil {
				t.Fatal("old ordinary capture accepted")
			}
			old.CaptureCheckpoint(filepath.Join(work, "late.txt"), &text)
			old.UncaptureCheckpoint(path)
			if files := old.ListCheckpointPaths(); len(files) != 0 {
				t.Fatalf("old list exposed new turn: %v", files)
			}
			if files := current.ListCheckpointPaths(); len(files) != 1 || files[0] != "a.txt" {
				t.Fatalf("new turn modified by old callbacks: %v", files)
			}
			if err := old.CheckCheckpoint(); err == nil {
				t.Fatal("old tool context remains active")
			}
		})
	}
}

func TestDiskBaselineChildSessionUsesParentTurn(t *testing.T) {
	work := t.TempDir()
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
	path := filepath.Join(work, "a.txt")
	if err := os.WriteFile(path, []byte("parent original"), 0o600); err != nil {
		t.Fatal(err)
	}
	end, err := a.beginCheckpointTurn("parent-session", work, "child work")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	uctx := &tool.UseContext{WorkDir: work, SessionID: "child-session", AgentRole: "task"}
	a.bindCheckpoint(uctx)
	reg := tool.NewRegistry()
	reg.Register(tool.NewBashTool())
	result := engine.NewToolExecutor(reg, nil).Execute(t.Context(), engine.ToolCall{Name: tool.BashToolName, Input: json.RawMessage(`{"command":"printf child > a.txt"}`)}, engine.ToolEnv{UseContext: uctx})
	if result.IsError {
		t.Fatalf("child tool rejected: %+v", result.Content)
	}
	if files := a.listCheckpointPaths(); len(files) != 1 || files[0] != "a.txt" {
		t.Fatalf("parent captures=%v", files)
	}
	end()
	if _, err := a.RewindCode("parent-session", work, 0); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "parent original" {
		t.Fatalf("undo=%q err=%v", got, err)
	}
}

func TestChildTodoMemoryKeepsParentCheckpointActive(t *testing.T) {
	a := newTodoMemoryApp(t)
	work := a.Config.WorkDir
	path := filepath.Join(work, "a.txt")
	if err := os.WriteFile(path, []byte("parent original"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCtx, end, err := a.beginCheckpointRun(t.Context(), "parent-session", work, "child work")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	parentStore := a.ckpt.store
	uctx := &tool.UseContext{WorkDir: work, SessionID: "child-session", AgentRole: "task"}
	a.bindRunCheckpoint(runCtx, uctx)

	a.recordTodoSessionMemory(runCtx, "child-session", work, []tool.TodoItem{{ID: "child", Content: "edit a.txt", Status: "in_progress"}})
	_, todos := todoSnapshot(t, a, "child-session", work)
	if len(todos) != 1 || todos[0].ID != "child" {
		t.Fatalf("child todo not recorded: %+v", todos)
	}
	reg := tool.NewRegistry()
	reg.Register(tool.NewBashTool())
	result := engine.NewToolExecutor(reg, nil).Execute(runCtx, engine.ToolCall{Name: tool.BashToolName, Input: json.RawMessage(`{"command":"printf child > a.txt"}`)}, engine.ToolEnv{UseContext: uctx})
	if result.IsError {
		t.Fatalf("child Bash after TodoWrite failed: %+v", result.Content)
	}
	if a.ckpt.store != parentStore || a.fingerprintBaseline() == nil {
		t.Fatal("child TodoWrite replaced the parent checkpoint")
	}
	turn, files := a.checkpointTurnAndFiles("parent-session", work)
	if turn != 0 || len(files) != 1 || files[0] != "a.txt" || storeActiveTurnPrompt(a, "parent-session", work) != "child work" {
		t.Fatalf("parent checkpoint: turn=%d files=%v", turn, files)
	}
	end()
	restored, err := a.RewindCode("parent-session", work, 0)
	if err != nil || len(restored.Errors) != 0 {
		t.Fatalf("undo=%+v err=%v", restored, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "parent original" {
		t.Fatalf("undo=%q err=%v", got, err)
	}
}

func TestCheckpointQueriesKeepRunningBashActive(t *testing.T) {
	for _, query := range []string{"same-session", "other-session", "other-workdir"} {
		t.Run(query, func(t *testing.T) {
			work, otherWork := t.TempDir(), t.TempDir()
			a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
			// Give the other session a checkpoint to list and name.
			endOther, err := a.beginCheckpointTurn("other-session", work, "other prompt")
			if err != nil {
				t.Fatal(err)
			}
			endOther()
			path := filepath.Join(work, "a.txt")
			if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			runCtx, end, err := a.beginCheckpointRun(t.Context(), "parent-session", work, "parent prompt")
			if err != nil {
				t.Fatal(err)
			}
			defer end()
			parentStore := a.ckpt.store
			uctx := &tool.UseContext{WorkDir: work, SessionID: "parent-session"}
			a.bindRunCheckpoint(runCtx, uctx)
			original := "original"
			if err := uctx.PrepareCheckpoint(path, &original); err != nil {
				t.Fatal(err)
			}
			reg := tool.NewRegistry()
			reg.Register(tool.NewBashTool())
			x := engine.NewToolExecutor(reg, nil)
			started, proceed := make(chan struct{}), make(chan struct{})
			ctx, cancel := context.WithTimeout(runCtx, 10*time.Second)
			done := make(chan engine.ToolResult, 1)
			finished := make(chan struct{})
			defer func() {
				cancel()
				<-finished
			}()
			go func() {
				defer close(finished)
				done <- x.Execute(ctx, engine.ToolCall{Name: tool.BashToolName, Input: json.RawMessage(`{"command":"printf changed > a.txt; printf command-output"}`)}, engine.ToolEnv{
					UseContext: uctx,
					OnInvokeStart: func() {
						close(started)
						select {
						case <-proceed:
						case <-ctx.Done():
						}
					},
				})
			}()
			select {
			case <-started:
			case result := <-done:
				t.Fatalf("Bash stopped before invocation: %+v", result.Content)
			case <-ctx.Done():
				t.Fatal("Bash did not reach invocation")
			}

			sessionID, queryWork := "parent-session", work
			if query == "other-session" {
				sessionID = "other-session"
			}
			if query == "other-workdir" {
				queryWork = otherWork
			}
			listed, err := a.ListCheckpoints(sessionID, queryWork)
			if err != nil || len(listed) != 1 {
				t.Fatalf("list=%+v err=%v", listed, err)
			}
			if _, err := a.NameCheckpoint(sessionID, queryWork, 0, "queried"); err != nil {
				t.Fatal(err)
			}
			turn, files := a.checkpointTurnAndFiles(sessionID, queryWork)
			prompt := storeActiveTurnPrompt(a, sessionID, queryWork)
			if query == "same-session" && (turn != 0 || len(files) != 1 || files[0] != "a.txt" || prompt != "parent prompt") {
				t.Fatalf("active query: turn=%d files=%v prompt=%q", turn, files, prompt)
			}
			close(proceed)
			select {
			case result := <-done:
				if result.IsError || result.Content == nil || !strings.Contains(result.Content.Text, "command-output") {
					t.Fatalf("Bash result lost after checkpoint query: %+v", result.Content)
				}
			case <-ctx.Done():
				t.Fatal("Bash did not finish")
			}
			if a.ckpt.store != parentStore || a.fingerprintBaseline() == nil {
				t.Fatal("checkpoint query replaced active parent store or baseline")
			}
			if files := parentStore.TurnFiles(0); len(files) != 1 || files[0] != "a.txt" {
				t.Fatalf("parent captures=%v", files)
			}
			end()
			restored, err := a.RewindCode("parent-session", work, 0)
			if err != nil || len(restored.Errors) != 0 {
				t.Fatalf("undo=%+v err=%v", restored, err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != "original" {
				t.Fatalf("undo=%q err=%v", got, err)
			}
		})
	}
}

func TestDiskBaselineOrdinaryCheckpointDirectoryIsIncluded(t *testing.T) {
	work := t.TempDir()
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
	path := filepath.Join(work, "fixtures", "example.ckpt", "config.txt")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	end, err := a.beginCheckpointTurn("main", work, "fixture edit")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	uctx := &tool.UseContext{WorkDir: work}
	a.bindCheckpoint(uctx)
	reg := tool.NewRegistry()
	reg.Register(tool.NewEditTool(), tool.NewBashTool())
	x := engine.NewToolExecutor(reg, nil)
	for _, call := range []engine.ToolCall{
		{Name: tool.EditToolName, Input: json.RawMessage(`{"path":"fixtures/example.ckpt/config.txt","old_string":"original","new_string":"edited"}`)},
		{Name: tool.BashToolName, Input: json.RawMessage(`{"command":"true"}`)},
	} {
		result := x.Execute(t.Context(), call, engine.ToolEnv{UseContext: uctx})
		if result.IsError {
			t.Fatalf("%s failed: %+v", call.Name, result.Content)
		}
	}
	if files := a.listCheckpointPaths(); len(files) != 1 || files[0] != "fixtures/example.ckpt/config.txt" {
		t.Fatalf("fixture capture dropped: %v", files)
	}
	end()
	if _, err := a.RewindCode("main", work, 0); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "original" {
		t.Fatalf("undo=%q err=%v", got, err)
	}
}

func TestDiskBaselineUnderWorkDirDoesNotSnapshotItself(t *testing.T) {
	work := t.TempDir()
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: filepath.Join(work, "sessions")}}}
	if err := os.WriteFile(filepath.Join(work, "source.txt"), []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	end, err := a.beginCheckpointTurn("main", work, "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	baseline := a.fingerprintBaseline()
	if len(baseline) != 1 || !baseline["source.txt"].Exists {
		t.Fatalf("checkpoint files recursively snapshotted: %+v", baseline)
	}
	after, err := tool.SnapshotWorkDir(work, tool.FingerprintOptions{ExcludeDir: a.ckpt.store.Root()}, false)
	if err != nil || len(tool.DiffFingerprints(baseline, after)) != 0 {
		t.Fatalf("checkpoint staging appeared as a mutation: %+v err=%v", after, err)
	}
}

func TestDiskBaselineSaveFailureAbortsSnapshotAndCleansStage(t *testing.T) {
	work, sessions := t.TempDir(), t.TempDir()
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: sessions}}}
	store, err := a.ensureCheckpointStore("main", work)
	if err != nil {
		t.Fatal(err)
	}
	turnDir := filepath.Join(store.Root(), "turns", "0000")
	if err := os.MkdirAll(turnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(turnDir, "baseline"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "source.txt"), []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	end, err := a.beginCheckpointTurn("main", work, "snapshot must fail")
	if err == nil || end != nil || a.fingerprintBaseline() != nil {
		t.Fatalf("failed snapshot was accepted: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(turnDir, "baseline")); !os.IsNotExist(err) {
		t.Fatalf("failed stage was not cleaned: %v", err)
	}
	if files := store.TurnFiles(0); len(files) != 0 {
		t.Fatalf("failed snapshot created undo entries: %v", files)
	}
}

func TestDiskBaselineCancelledBashKeepsUndoAndReleasesStage(t *testing.T) {
	work := t.TempDir()
	a := &App{Config: config.Config{WorkDir: work, Session: config.SessionConfig{Dir: t.TempDir()}}}
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	end, err := a.beginCheckpointTurn("main", work, "cancel shell")
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	reg := tool.NewRegistry()
	reg.Register(tool.NewBashTool())
	x := engine.NewToolExecutor(reg, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan engine.ToolResult, 1)
	go func() {
		done <- x.Execute(ctx, engine.ToolCall{Name: tool.BashToolName, Input: json.RawMessage(`{"command":"printf changed > a.txt; exec sleep 60"}`)}, engine.ToolEnv{UseContext: &tool.UseContext{
			WorkDir: work, CaptureCheckpoint: a.captureCheckpoint,
			CaptureBaselineCheckpoint: a.captureBaselineCheckpoint,
			FingerprintBaseline:       a.fingerprintBaseline(),
		}})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		body, _ := os.ReadFile(filepath.Join(work, "a.txt"))
		if string(body) == "changed" {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("shell did not write before cancellation")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case result := <-done:
		if !result.IsError {
			t.Fatal("cancelled shell succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled shell did not return")
	}
	end()
	if a.fingerprintBaseline() != nil {
		t.Fatal("cancelled turn retained baseline")
	}
	result, err := a.RewindCode("main", work, 0)
	if err != nil || len(result.Errors) != 0 {
		t.Fatalf("rewind=%+v err=%v", result, err)
	}
	got, err := os.ReadFile(filepath.Join(work, "a.txt"))
	if err != nil || string(got) != "original" {
		t.Fatalf("a.txt=%q err=%v", got, err)
	}
}

func TestRewindCodeRestoresBashFingerprintCapture(t *testing.T) {
	work := t.TempDir()
	sessionDir := t.TempDir()
	a := &App{Config: config.Config{
		WorkDir: work,
		Session: config.SessionConfig{Dir: sessionDir, DefaultSession: "main"},
	}}

	if err := os.WriteFile(filepath.Join(work, "shell.txt"), []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.beginCheckpointTurn("main", work, "bash mutate")

	before := a.fingerprintBaseline()
	if before == nil {
		t.Fatal("expected turn-start fingerprint baseline")
	}
	if err := os.WriteFile(filepath.Join(work, "shell.txt"), []byte("after"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "shell-new.txt"), []byte("created"), 0o644); err != nil {
		t.Fatal(err)
	}
	after, err := tool.SnapshotWorkDir(work, tool.FingerprintOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range tool.DiffFingerprints(before, after) {
		if err := a.captureBaselineCheckpoint(filepath.Join(work, filepath.FromSlash(change.Path)), before[change.Path].Exists); err != nil {
			t.Fatal(err)
		}
	}

	result, err := a.RewindCode("main", work, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Restored) != 1 || result.Restored[0] != "shell.txt" {
		t.Fatalf("restored = %#v", result.Restored)
	}
	if len(result.Deleted) != 1 || result.Deleted[0] != "shell-new.txt" {
		t.Fatalf("deleted = %#v", result.Deleted)
	}
	got, err := os.ReadFile(filepath.Join(work, "shell.txt"))
	if err != nil || string(got) != "before" {
		t.Fatalf("shell.txt = %q err=%v", got, err)
	}
}

func TestRewindIgnoresBashEphemeralCreateDelete(t *testing.T) {
	work := t.TempDir()
	sessionDir := t.TempDir()
	a := &App{Config: config.Config{
		WorkDir: work,
		Session: config.SessionConfig{Dir: sessionDir, DefaultSession: "main"},
	}}
	if err := os.WriteFile(filepath.Join(work, "keep.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.beginCheckpointTurn("main", work, "temp then delete")
	baseline := a.fingerprintBaseline()

	// Simulate Bash #1: create temp + mutate keep.
	if err := os.WriteFile(filepath.Join(work, "temp.txt"), []byte("tmp"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "keep.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	mid, err := tool.SnapshotWorkDir(work, tool.FingerprintOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range tool.DiffFingerprints(baseline, mid) {
		if err := a.captureBaselineCheckpoint(filepath.Join(work, filepath.FromSlash(change.Path)), baseline[change.Path].Exists); err != nil {
			t.Fatal(err)
		}
	}
	if files := a.listCheckpointPaths(); len(files) != 2 {
		t.Fatalf("after create captures = %#v", files)
	}

	// Simulate Bash #2: delete temp (nets out vs turn start).
	if err := os.Remove(filepath.Join(work, "temp.txt")); err != nil {
		t.Fatal(err)
	}
	after, err := tool.SnapshotWorkDir(work, tool.FingerprintOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}
	changed := map[string]bool{}
	for _, change := range tool.DiffFingerprints(baseline, after) {
		if err := a.captureBaselineCheckpoint(filepath.Join(work, filepath.FromSlash(change.Path)), baseline[change.Path].Exists); err != nil {
			t.Fatal(err)
		}
		changed[change.Path] = true
	}
	for _, path := range a.listCheckpointPaths() {
		if changed[path] {
			continue
		}
		b := baseline[path]
		aFP := after[path]
		beforeExists := b.Exists
		afterExists := aFP.Exists
		match := (!beforeExists && !afterExists) || (beforeExists && afterExists && b.Hash == aFP.Hash)
		if match {
			a.uncaptureCheckpoint(filepath.Join(work, filepath.FromSlash(path)))
		}
	}
	files := a.listCheckpointPaths()
	if len(files) != 1 || files[0] != "keep.txt" {
		t.Fatalf("after ephemeral delete captures = %#v", files)
	}

	result, err := a.RewindCode("main", work, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Deleted) != 0 {
		t.Fatalf("should not delete ephemeral temp, deleted=%#v", result.Deleted)
	}
	if len(result.Restored) != 1 || result.Restored[0] != "keep.txt" {
		t.Fatalf("restored = %#v", result.Restored)
	}
	got, err := os.ReadFile(filepath.Join(work, "keep.txt"))
	if err != nil || string(got) != "v1" {
		t.Fatalf("keep.txt = %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(work, "temp.txt")); !os.IsNotExist(err) {
		t.Fatalf("temp should remain absent, err=%v", err)
	}
}
