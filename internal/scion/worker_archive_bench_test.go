package scion

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/contextcompression"
)

func workerArchiveFixture(tb testing.TB) *contextcompression.State {
	tb.Helper()
	f, err := os.CreateTemp(tb.TempDir(), "cold-archive-*")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { f.Close() })
	archive := contextcompression.NewDiskArchive(f)
	state := contextcompression.New()
	chunk := strings.Repeat("x", 1<<20)
	for i := 0; i < 40; i++ {
		ref := fmt.Sprintf("m%d", i+1)
		entry := contextcompression.Entry{Ref: ref, Message: sdk.NewUserMessage(sdk.NewTextBlock(chunk))}
		data, err := json.Marshal(entry)
		if err != nil {
			tb.Fatal(err)
		}
		offset, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := f.Write(data); err != nil {
			tb.Fatal(err)
		}
		state.Sources = append(state.Sources, archive.Entry(ref, offset, int64(len(data))))
	}
	state.Blocks = []contextcompression.Block{{Ref: "b1", Summary: "cold evidence", Children: []string{state.Sources[0].Ref}}}
	state.Active = []string{"b1"}
	return state
}

func BenchmarkWorkerFrameColdArchive(b *testing.B) {
	state := workerArchiveFixture(b)
	snapshot := agent.Snapshot{Compression: state}
	frames := []WorkerFrame{
		{Kind: "init", Init: &WorkerInit{Version: WorkerProtocolVersion, Snapshot: snapshot, ParentContext: snapshot}},
		{Kind: "checkpoint", Checkpoint: &agent.Checkpoint{Snapshot: snapshot, Stage: "tool_end"}},
		{Kind: "result", Result: &agent.AgentResult{AgentID: "child", Output: "done"}},
	}
	for _, frame := range frames {
		b.Run(frame.Kind, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				reader, writer := io.Pipe()
				sent := make(chan error, 1)
				go func() { sent <- JSONWorkerWriter(writer)(context.Background(), frame); writer.Close() }()
				var received WorkerFrame
				if err := json.NewDecoder(reader).Decode(&received); err != nil {
					b.Fatal(err)
				}
				reader.Close()
				if err := <-sent; err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
