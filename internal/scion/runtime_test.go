package scion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	scionagent "github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func TestNativeProcessHelper(t *testing.T) {
	if os.Getenv("SOLCODE_NATIVE_RUNTIME_HELPER") != "1" {
		return
	}
	if os.Getenv("SOLCODE_NATIVE_RUNTIME_SLEEP") == "1" {
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	decoder := json.NewDecoder(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for {
		var request map[string]any
		if err := decoder.Decode(&request); err != nil {
			os.Exit(0)
		}
		cwd, _ := os.Getwd()
		switch request["op"] {
		case "log":
			fmt.Fprint(os.Stderr, strings.Repeat("L", nativeLogLimit*2)+"tail-marker")
		case "descendant":
			child := exec.Command(os.Args[0], "-test.run=^TestNativeProcessHelper$")
			child.Env = append(os.Environ(), "SOLCODE_NATIVE_RUNTIME_SLEEP=1")
			child.Stdout = os.Stdout
			child.Stderr = os.Stderr
			if err := child.Start(); err != nil {
				os.Exit(2)
			}
			request["child_pid"] = child.Process.Pid
		}
		request["cwd"] = cwd
		request["env"] = os.Getenv("SOLCODE_NATIVE_RUNTIME_VALUE")
		if err := encoder.Encode(request); err != nil {
			os.Exit(3)
		}
		if request["op"] == "exit" || request["op"] == "exec" {
			os.Exit(0)
		}
	}
}

func testNativeRuntime(t *testing.T) *NativeRuntime {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewNativeRuntime(executable, []string{"-test.run=^TestNativeProcessHelper$"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rt.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return rt
}
func testRunConfig(t *testing.T, name, runID string) scionruntime.RunConfig {
	t.Helper()
	return scionruntime.RunConfig{Name: name, Workspace: t.TempDir(), Env: []string{"SOLCODE_NATIVE_RUNTIME_HELPER=1", "SOLCODE_NATIVE_RUNTIME_VALUE=worker-value"}, Labels: map[string]string{api.LabelRunID: runID, api.LabelAgentID: name, "scion.project_id": "test-project"}}
}
func nativeExchange(t *testing.T, conn *Connection, value any) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := conn.WriteJSONContext(ctx, value); err != nil {
		t.Fatal(err)
	}
	result := make(chan map[string]any, 1)
	failure := make(chan error, 1)
	go func() {
		var reply map[string]any
		if err := json.NewDecoder(conn.Stdout).Decode(&reply); err != nil {
			failure <- err
			return
		}
		result <- reply
	}()
	select {
	case reply := <-result:
		return reply
	case err := <-failure:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return nil
}

func TestNativeRuntimeCWDProtocolAndLogs(t *testing.T) {
	rt := testNativeRuntime(t)
	cfg := testRunConfig(t, "worker-a", "run-a")
	before, _ := os.Getwd()
	id, err := rt.Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := rt.Connection(id)
	if err != nil {
		t.Fatal(err)
	}
	reply := nativeExchange(t, conn, map[string]any{"op": "hello", "secret": "protocol-only"})
	canonical, _ := filepath.EvalSymlinks(cfg.Workspace)
	if reply["cwd"] != canonical || reply["env"] != "worker-value" {
		t.Fatalf("reply=%v", reply)
	}
	after, _ := os.Getwd()
	if before != after {
		t.Fatalf("host cwd changed from %s to %s", before, after)
	}
	_ = nativeExchange(t, conn, map[string]any{"op": "log"})
	logs, err := rt.GetLogs(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) > nativeLogLimit || !strings.HasSuffix(logs, "tail-marker") || strings.Contains(logs, "protocol-only") {
		t.Fatalf("invalid logs length=%d tail=%q", len(logs), logs[max(0, len(logs)-20):])
	}
	list, err := rt.List(t.Context(), map[string]string{api.LabelAgentID: "worker-a"})
	if err != nil || len(list) != 1 || list[0].RunID != "run-a" || list[0].Phase != "running" {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	list[0].Labels[api.LabelRunID] = "modified"
	if err := rt.SendJSON(t.Context(), id, "old-run", map[string]any{}); !errors.Is(err, scionruntime.ErrRunMismatch) {
		t.Fatalf("stale send: %v", err)
	}
	if err := rt.Stop(t.Context(), scionruntime.RunRef{ID: id, RunID: "old-run"}); !errors.Is(err, scionruntime.ErrRunMismatch) {
		t.Fatalf("stale stop: %v", err)
	}
	if err := rt.Delete(t.Context(), scionruntime.RunRef{ID: id, RunID: "old-run"}); !errors.Is(err, scionruntime.ErrRunMismatch) {
		t.Fatalf("stale delete: %v", err)
	}
	_ = nativeExchange(t, conn, map[string]any{"op": "still-running"})
	output, err := rt.ExecWithStdin(t.Context(), id, []string{rt.Executable(), "-test.run=^TestNativeProcessHelper$"}, strings.NewReader("{\"op\":\"exec\"}\n"))
	if err != nil || !strings.Contains(output, "worker-value") {
		t.Fatalf("exec output=%q error=%v", output, err)
	}
	_ = nativeExchange(t, conn, map[string]any{"op": "exit"})
	if err := conn.Wait(); err != nil {
		t.Fatal(err)
	}
	list, _ = rt.List(t.Context(), nil)
	if len(list) != 1 || list[0].Phase != "stopped" {
		t.Fatalf("phase=%+v", list)
	}
}

func TestNativeRuntimeCancellationAndConflicts(t *testing.T) {
	rt := testNativeRuntime(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := testRunConfig(t, "worker-a", "run-a")
	id, err := rt.Run(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	conn, _ := rt.Connection(id)
	_ = nativeExchange(t, conn, map[string]any{"op": "hello"})
	cfg.Labels[api.LabelRunID] = "run-b"
	if _, err := rt.Run(t.Context(), cfg); !errors.Is(err, scionruntime.ErrRunConflict) {
		t.Fatalf("conflicting run: %v", err)
	}
	cfg.Labels["scion.project_id"] = "other-project"
	other, err := rt.Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if other == id {
		t.Fatal("independent processes share an ID")
	}
	cancel()
	select {
	case <-conn.Done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled worker survived")
	}
	list, _ := rt.List(t.Context(), map[string]string{"scion.project_id": "test-project"})
	if len(list) != 1 || list[0].RunID != "run-a" || list[0].Phase != "stopped" {
		t.Fatalf("configuration mutated: %+v", list)
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	cancel2()
	cfg.Name = "cancelled-before-start"
	if _, err := rt.Run(ctx2, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled start=%v", err)
	}
}

func TestNativeRuntimeConcurrentStop(t *testing.T) {
	rt := testNativeRuntime(t)
	cfg := testRunConfig(t, "worker", "run")
	id, err := rt.Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	conn, _ := rt.Connection(id)
	_ = nativeExchange(t, conn, map[string]any{"op": "hello"})
	results := make(chan error, 4)
	for range 4 {
		go func() { results <- rt.Stop(t.Context(), scionruntime.RunRef{ID: id, RunID: "run"}) }()
	}
	for range 4 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}

func TestNativeRuntimeArtifactsAndUnsupportedFeatures(t *testing.T) {
	rt := testNativeRuntime(t)
	if exists, err := rt.ImageExists(t.Context(), rt.Executable()); err != nil || !exists {
		t.Fatalf("exists=%v err=%v", exists, err)
	}
	if id, err := rt.ImageID(t.Context(), rt.Executable()); err != nil || !strings.HasPrefix(id, "sha256:") {
		t.Fatalf("id=%s err=%v", id, err)
	}
	if exists, err := rt.ImageExists(t.Context(), filepath.Join(t.TempDir(), "missing")); err != nil || exists {
		t.Fatalf("exists=%v err=%v", exists, err)
	}
	if err := rt.PullImage(t.Context(), "docker-image"); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if err := rt.RemoveImage(t.Context(), rt.Executable()); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if _, _, err := rt.DeliverMessage(t.Context(), "agent", &agentcontrol.DeliverRequest{}); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	cfg := testRunConfig(t, "worker", "run")
	cfg.CommandArgs = []string{"override"}
	if _, err := rt.Run(t.Context(), cfg); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("argument override: %v", err)
	}
}

func TestNativeManagerUsesAcknowledgedNativeDelivery(t *testing.T) {
	rt := testNativeRuntime(t)
	var conn *Connection
	delivered := false
	manager := NewNativeManager(rt, func(ctx context.Context, agentID string, req *agentcontrol.DeliverRequest) (int, agentcontrol.DeliverResponse, error) {
		if agentID != "worker" || req.Text == nil {
			return 0, agentcontrol.DeliverResponse{}, fmt.Errorf("invalid delivery target or payload")
		}
		if err := conn.WriteJSONContext(ctx, map[string]any{"op": "deliver", "text": *req.Text}); err != nil {
			return 0, agentcontrol.DeliverResponse{}, err
		}
		var ack map[string]any
		if err := json.NewDecoder(conn.Stdout).Decode(&ack); err != nil {
			return 0, agentcontrol.DeliverResponse{}, err
		}
		if ack["text"] != "hello worker" {
			return 0, agentcontrol.DeliverResponse{}, fmt.Errorf("worker did not acknowledge text")
		}
		delivered = true
		return 200, agentcontrol.DeliverResponse{Outcome: agentcontrol.OutcomeDelivered}, nil
	})
	defer manager.Close()
	cfg := testRunConfig(t, "worker", "run")
	id, err := rt.Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	conn, err = rt.Connection(id)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := manager.Message(scionagent.WithDeliveryMessageID(ctx, "message-1"), "worker", "test-project", "hello worker", true); err != nil {
		t.Fatal(err)
	}
	if !delivered {
		t.Fatal("manager bypassed the native delivery handler")
	}
}

func TestNativeRuntimeWriteContextCancellation(t *testing.T) {
	rt := testNativeRuntime(t)
	cfg := testRunConfig(t, "blocked", "run")
	cfg.Env = append(cfg.Env, "SOLCODE_NATIVE_RUNTIME_SLEEP=1")
	id, err := rt.Run(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	conn, _ := rt.Connection(id)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err = conn.WriteJSONContext(ctx, map[string]any{"large": strings.Repeat("x", 4*1024*1024)})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked write=%v", err)
	}
	if err := rt.Stop(t.Context(), scionruntime.RunRef{ID: id, RunID: "run", StopTimeout: 20 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(conn.Stdout); err != nil {
		t.Fatal(err)
	}
}
