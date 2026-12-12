package scion

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/solosw/solcode/internal/agent"
)

func BenchmarkWorkerFrameExternalArchive(b *testing.B) {
	state := workerArchiveFixture(b)
	snapshot := agent.Snapshot{Compression: state}
	frames := []WorkerFrame{
		{Kind: "init", Init: &WorkerInit{Version: WorkerProtocolVersion, Snapshot: snapshot, ParentContext: snapshot}},
		{Kind: "checkpoint", Checkpoint: &agent.Checkpoint{Snapshot: snapshot, Stage: "tool_end"}},
		{Kind: "result", Result: &agent.AgentResult{AgentID: "child", Output: "done"}},
	}
	dir := b.TempDir()
	outbound := &workerArchives{dir: dir, sender: "host"}
	inbound := &workerArchives{dir: dir, sender: "worker"}
	for _, frame := range frames {
		b.Run(frame.Kind, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				wire, err := outbound.externalize(context.Background(), frame)
				if err != nil {
					b.Fatal(err)
				}
				reader, writer := io.Pipe()
				sent := make(chan error, 1)
				go func() { sent <- JSONWorkerWriter(writer)(context.Background(), wire); writer.Close() }()
				var received WorkerFrame
				if err := json.NewDecoder(reader).Decode(&received); err != nil {
					b.Fatal(err)
				}
				reader.Close()
				if err := <-sent; err != nil {
					b.Fatal(err)
				}
				if err := inbound.hydrate(context.Background(), &received); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
