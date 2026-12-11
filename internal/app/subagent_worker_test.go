package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/httpproxy"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/scion"
	"github.com/solosw/solcode/internal/tool"
)

type workerFakeClient struct {
	calls       int
	toolID      string
	expectInbox bool
}

func (c *workerFakeClient) Create(ctx context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.expectInbox {
		found := false
		for _, m := range req.Messages {
			for _, b := range m.Content {
				if b.OfText != nil && strings.Contains(b.OfText.Text, "inbox-payload") {
					found = true
				}
			}
		}
		if !found {
			return nil, errors.New("model called before inbox injection")
		}
	}
	var message sdk.Message
	raw := `{"id":"m","type":"message","role":"assistant","model":"worker-test","stop_reason":"end_turn","content":[{"type":"text","text":"worker complete"}],"usage":{"input_tokens":13,"output_tokens":3}}`
	if c.calls == 0 {
		raw = fmt.Sprintf(`{"id":"m","type":"message","role":"assistant","model":"worker-test","stop_reason":"tool_use","content":[{"type":"tool_use","id":%q,"name":"AskParent","input":{"question":"choose path","options":[]}}],"usage":{"input_tokens":11,"output_tokens":2}}`, c.toolID)
	}
	c.calls++
	if err := json.Unmarshal([]byte(raw), &message); err != nil {
		return nil, err
	}
	if req.OnTextDelta != nil && message.StopReason == "end_turn" {
		req.OnTextDelta("worker complete")
	}
	return &message, nil
}

func TestSubagentWorkerProcessHelper(t *testing.T) {
	if os.Getenv("SOLCODE_SUBAGENT_WORKER_TEST") != "1" {
		return
	}
	err := runSubagentWorker(context.Background(), os.Stdin, os.Stdout, func(init scion.WorkerInit, peer *scion.WorkerPeer, cancel context.CancelFunc) *engine.Engine {
		ec := workerEngineConfig(init, peer, cancel)
		ec.Client = &workerFakeClient{toolID: init.Agent.RunID + "-ask", expectInbox: init.Agent.Prompt == "inbox-test"}
		if init.Agent.Prompt == "nested-events-test" {
			ec.Client = &workerNestedClient{}
		}
		if init.Agent.Prompt == "coordinator-nested-test" {
			ec.Client = &workerCoordinatorClient{}
		}
		if strings.HasPrefix(init.Agent.Prompt, "memory-proxy-test") {
			ec.Client = &workerMemoryClient{status: init.Agent.Description}
		}
		ec.Stream = false
		ec.Hooks = nil
		return engine.NewEngine(ec)
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}
func workerTestInit() scion.WorkerInit {
	return scion.WorkerInit{Version: scion.WorkerProtocolVersion, Config: config.Config{APIKey: "private-worker-credential", Model: "worker-test", MaxTokens: 100, MaxContextTokens: 20000, MaxTurns: 4, PermissionMode: permission.ModeBypass}, Tools: []tool.ToolInfo{{Name: tool.AskParentToolName, Description: "Ask the parent", Parameters: map[string]any{"type": "object"}}}}
}
func newTestSubagentRunner(t *testing.T, snapshot func() (scion.WorkerInit, error), execute func(context.Context, agent.AgentConfig, engine.ToolCall, *tool.UseContext) engine.ToolResult, progress func(tool.AgentProgressEvent), usage func(engine.Usage)) *nativeSubagentRunner {
	t.Helper()
	t.Setenv("SOLCODE_SUBAGENT_WORKER_TEST", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runner, err := newNativeSubagentRunner(executable, []string{"-test.run=^TestSubagentWorkerProcessHelper$"}, snapshot, execute, progress, usage, func() string { return "bypass" })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return runner
}
func workerAgent(t *testing.T) agent.AgentConfig {
	t.Helper()
	dir := t.TempDir()
	return agent.AgentConfig{ID: "worker", RunID: "run-1", ParentID: "main", ParentSessionID: "parent-session", Role: agent.AgentRoleTask, WorkDir: dir, ProjectDir: dir, WorkspaceMode: agent.WorkspaceShared, Prompt: "do the task", Model: "worker-test", MaxTurns: 4}
}

func TestNativeSubagentRunnerCheckpointAskParentProgressAndResume(t *testing.T) {
	cfg := workerAgent(t)
	var mu sync.Mutex
	var saved []agent.Checkpoint
	var progress []tool.AgentProgressEvent
	var usage int
	var calls int
	var snapshots atomic.Int32
	runner := newTestSubagentRunner(t, func() (scion.WorkerInit, error) { snapshots.Add(1); return workerTestInit(), nil }, func(ctx context.Context, actual agent.AgentConfig, call engine.ToolCall, uctx *tool.UseContext) engine.ToolResult {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if actual.ID != cfg.ID || uctx.AgentID != string(cfg.ID) || uctx.RunID != actual.RunID || uctx.WorkDir != cfg.WorkDir || call.Name != tool.AskParentToolName {
			t.Errorf("bad tool context: %+v %+v", actual, uctx)
		}
		if len(saved) == 0 || len(agent.PendingToolIDs(saved[len(saved)-1].Messages)) != 1 {
			t.Error("worker executed tool before its checkpoint was acknowledged")
		}
		return engine.ToolResult{Content: tool.Result("use path A")}
	}, func(event tool.AgentProgressEvent) { mu.Lock(); progress = append(progress, event); mu.Unlock() }, func(engine.Usage) { mu.Lock(); usage++; mu.Unlock() })
	save := func(cp agent.Checkpoint) error { mu.Lock(); defer mu.Unlock(); saved = append(saved, cp); return nil }
	result := runner.RunSession(t.Context(), agent.SessionRequest{Config: cfg, Save: save})
	if result.Error != "" || result.Output != "worker complete" {
		t.Fatalf("result=%+v", result)
	}
	mu.Lock()
	if calls != 1 || usage == 0 || len(progress) == 0 || len(saved) == 0 {
		t.Fatalf("calls=%d usage=%d progress=%d saved=%d", calls, usage, len(progress), len(saved))
	}
	last := saved[len(saved)-1].Snapshot
	text := ""
	for _, event := range progress {
		if event.Kind == "text_delta" {
			text += event.Output
		}
	}
	if text != "worker complete" {
		t.Errorf("progress text=%q", text)
	}
	mu.Unlock()
	cfg.RunID = "run-2"
	cfg.Prompt = "continue"
	result = runner.RunSession(t.Context(), agent.SessionRequest{Config: cfg, Snapshot: last, Save: save})
	if result.Error != "" || snapshots.Load() != 2 {
		t.Fatalf("resume=%+v snapshots=%d", result, snapshots.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(saved[len(saved)-1].Messages) <= len(last.Messages) {
		t.Error("worker did not retain conversation across process replacement")
	}
	if calls != 2 {
		t.Fatalf("historical tools replayed: calls=%d", calls)
	}
}
func TestNativeSubagentRunnerCheckpointFailurePreventsTools(t *testing.T) {
	var calls atomic.Int32
	runner := newTestSubagentRunner(t, func() (scion.WorkerInit, error) { return workerTestInit(), nil }, func(context.Context, agent.AgentConfig, engine.ToolCall, *tool.UseContext) engine.ToolResult {
		calls.Add(1)
		return engine.ToolResult{}
	}, nil, nil)
	result := runner.RunSession(t.Context(), agent.SessionRequest{Config: workerAgent(t), Save: func(agent.Checkpoint) error { return errors.New("storage unavailable") }})
	if !strings.Contains(result.Error, "storage unavailable") || !result.NoRetry || calls.Load() != 0 {
		t.Fatalf("result=%+v calls=%d", result, calls.Load())
	}
}
func TestNativeSubagentRunnerCancelPersistsFinalCheckpoint(t *testing.T) {
	entered := make(chan struct{})
	var final atomic.Bool
	runner := newTestSubagentRunner(t, func() (scion.WorkerInit, error) { return workerTestInit(), nil }, func(ctx context.Context, _ agent.AgentConfig, _ engine.ToolCall, _ *tool.UseContext) engine.ToolResult {
		close(entered)
		<-ctx.Done()
		return engine.ToolResult{Content: tool.ErrorResult(ctx.Err().Error()), IsError: true}
	}, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan agent.AgentResult, 1)
	cfg := workerAgent(t)
	go func() {
		done <- runner.RunSession(ctx, agent.SessionRequest{Config: cfg, Save: func(cp agent.Checkpoint) error {
			if cp.Stage == "run_end" {
				final.Store(true)
			}
			return nil
		}})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached parent RPC")
	}
	cancel()
	select {
	case result := <-done:
		if !strings.Contains(result.Error, "canceled") || !result.NoRetry {
			t.Fatalf("result=%+v", result)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("cancel did not reap worker")
	}
	if !final.Load() {
		t.Error("worker cancellation skipped final checkpoint acknowledgement")
	}
	list, err := runner.runtime.List(t.Context(), nil)
	if err != nil || len(list) != 0 {
		t.Fatalf("worker registry survived cancellation: %+v %v", list, err)
	}
}
func TestSubagentWorkerParentEOFCancelsRun(t *testing.T) {
	previousProxy := httpproxy.Get()
	t.Cleanup(func() { httpproxy.Set(previousProxy) })
	input, hostWrite := io.Pipe()
	hostRead, output := io.Pipe()
	entered := make(chan struct{})
	stopped := make(chan error, 1)
	go func() {
		stopped <- runSubagentWorker(t.Context(), input, output, func(init scion.WorkerInit, peer *scion.WorkerPeer, cancel context.CancelFunc) *engine.Engine {
			ec := workerEngineConfig(init, peer, cancel)
			ec.Client = workerBlockingClient{entered: entered}
			return engine.NewEngine(ec)
		})
	}()
	peer := scion.NewWorkerPeer(t.Context(), hostRead, scion.JSONWorkerWriter(hostWrite), func(context.Context, scion.WorkerFrame) (scion.WorkerFrame, error) { return scion.WorkerFrame{}, nil })
	defer peer.Close()
	defer input.Close()
	defer hostRead.Close()
	defer output.Close()
	init := workerTestInit()
	init.Agent = workerAgent(t)
	if _, err := peer.Request(t.Context(), scion.WorkerFrame{Kind: "init", AgentID: string(init.Agent.ID), RunID: init.Agent.RunID, Init: &init}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("model did not start")
	}
	_ = hostWrite.Close()
	select {
	case err := <-stopped:
		if err == nil {
			t.Fatal("EOF unexpectedly succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("parent EOF left an orphan model call")
	}
}

type workerBlockingClient struct{ entered chan struct{} }

func (c workerBlockingClient) Create(ctx context.Context, _ cpanthropic.MessageRequest) (*sdk.Message, error) {
	close(c.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}
