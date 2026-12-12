package scion

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/contextcompression"
)

func TestWorkerPeerKeepsArchivesColdAcrossInitToolAndCheckpoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses the inline protocol")
	}
	state := workerArchiveFixture(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	hostConn, workerConn := net.Pipe()
	defer hostConn.Close()
	defer workerConn.Close()
	var externalFrames atomic.Int32
	writer := func(c net.Conn) func(context.Context, WorkerFrame) error {
		write := JSONWorkerWriter(c)
		return func(ctx context.Context, frame WorkerFrame) error {
			if len(frame.Archives) > 0 {
				externalFrames.Add(1)
				raw, err := json.Marshal(frame)
				if err != nil {
					return err
				}
				if len(raw) > 16<<10 {
					return errors.New("cold archive entered the JSON frame")
				}
			}
			return write(ctx, frame)
		}
	}
	var held *contextcompression.State
	assertCold := func(s *contextcompression.State) error {
		if s == nil || len(s.Sources) != 40 || len(s.Sources[0].Message.Content) != 0 {
			return errors.New("archive was decoded eagerly or lost")
		}
		if _, err := s.Messages(); err != nil {
			return err
		}
		held = s.Clone()
		return nil
	}
	checkpointErr := errors.New("durable checkpoint failed")
	host := NewWorkerPeer(t.Context(), hostConn, writer(hostConn), func(_ context.Context, frame WorkerFrame) (WorkerFrame, error) {
		switch frame.Kind {
		case "checkpoint":
			if err := assertCold(frame.Checkpoint.Compression); err != nil {
				return WorkerFrame{}, err
			}
			if frame.Checkpoint.Stage == "fail" {
				return WorkerFrame{}, checkpointErr
			}
		case "tool":
			if err := assertCold(frame.Tool.Context.ParentContext.Compression); err != nil {
				return WorkerFrame{}, err
			}
		default:
			return WorkerFrame{}, errors.New("unexpected worker frame")
		}
		return WorkerFrame{}, nil
	})
	defer host.Close()
	worker := NewWorkerPeer(t.Context(), workerConn, writer(workerConn), func(_ context.Context, frame WorkerFrame) (WorkerFrame, error) {
		if err := assertCold(frame.Init.Snapshot.Compression); err != nil {
			return WorkerFrame{}, err
		}
		return WorkerFrame{}, assertCold(frame.Init.ParentContext.Compression)
	})
	defer worker.Close()
	snapshot := agent.Snapshot{Compression: state}
	_, err := host.Request(t.Context(), WorkerFrame{Kind: "init", Init: &WorkerInit{Version: WorkerProtocolVersion, ArchiveDir: dir, Snapshot: snapshot, ParentContext: snapshot}})
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"tool_end", "tool_end", "fail"} {
		_, err = worker.Request(t.Context(), WorkerFrame{Kind: "checkpoint", Checkpoint: &agent.Checkpoint{Snapshot: snapshot, Stage: stage}})
		if stage == "fail" {
			if err == nil || err.Error() != checkpointErr.Error() {
				t.Fatalf("checkpoint failure not propagated: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
	_, err = worker.Request(t.Context(), WorkerFrame{Kind: "tool", Tool: &WorkerToolCall{Context: InvocationContext{ParentContext: snapshot}}})
	if err != nil {
		t.Fatal(err)
	}
	if externalFrames.Load() != 5 {
		t.Fatalf("external frames = %d", externalFrames.Load())
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("checkpoint files accumulated: %v %v", files, err)
	}
	if state.Sources == nil || len(state.Sources) != 40 {
		t.Fatal("sender state was mutated")
	}
	// An opened cold snapshot survives cleanup of the per-run directory.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	held.Active = []string{"m1"}
	messages, err := held.Messages()
	if err != nil || len(messages) != 1 || len(contextcompression.Text(messages[0])) == 0 {
		t.Fatalf("archived evidence lost after unlink: %v", err)
	}
}

func TestWorkerArchivesRejectSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses the inline protocol")
	}
	dir := t.TempDir()
	outside := t.TempDir() + "/outside.json"
	if err := os.WriteFile(outside, []byte(`{"compression":{"version":1}}`), 0600); err != nil {
		t.Fatal(err)
	}
	token := "worker-checkpoint-" + strings.Repeat("A", 26)
	if err := os.Symlink(outside, dir+"/"+token+".json"); err != nil {
		t.Fatal(err)
	}
	a := &workerArchives{dir: dir, sender: "host"}
	frame := WorkerFrame{Checkpoint: &agent.Checkpoint{}, Archives: map[string]string{"checkpoint": token}}
	if err := a.hydrate(t.Context(), &frame); err == nil {
		t.Fatal("accepted archive symlink")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerArchivesRejectForgedTokens(t *testing.T) {
	a := &workerArchives{dir: t.TempDir(), sender: "host"}
	for _, token := range []string{"../../outside", "/tmp/outside", "host-checkpoint-" + strings.Repeat("A", 26), "worker-checkpoint-" + strings.Repeat("A", 25) + "/"} {
		frame := WorkerFrame{Checkpoint: &agent.Checkpoint{}, Archives: map[string]string{"checkpoint": token}}
		if err := a.hydrate(t.Context(), &frame); err == nil {
			t.Fatalf("accepted token %q", token)
		}
	}
	frame := WorkerFrame{Archives: map[string]string{"unknown": "worker-unknown-" + strings.Repeat("A", 26)}}
	if err := a.hydrate(t.Context(), &frame); err == nil {
		t.Fatal("accepted unknown archive slot")
	}
}
