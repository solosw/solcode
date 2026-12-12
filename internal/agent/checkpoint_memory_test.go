package agent

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"weak"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/contextcompression"
)

func TestFinishedAgentReleasesParentContext(t *testing.T) {
	c := NewCoordinator(parentSessionRunner(func(context.Context, SessionRequest) AgentResult { return AgentResult{} }))
	defer c.Close()
	payload := new([1 << 20]byte)
	ref := weak.Make(payload)
	ctx := context.WithValue(t.Context(), struct{}{}, payload)
	id, err := c.Spawn(ctx, AgentConfig{ID: "child", ParentID: "main", ParentSessionID: "parent", WorkDir: t.TempDir(), Detached: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Wait(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		runtime.GC()
		if ref.Value() == nil {
			return
		}
	}
	t.Fatal("completed agent pins parent context values")
}

func BenchmarkAgentCheckpointPrefix(b *testing.B) {
	text := strings.Repeat("x", 4<<20)
	r := &Record{Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(text))}, Context: []int{0}, Compression: contextcompression.New()}
	cp := Checkpoint{Snapshot: Snapshot{Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(strings.Clone(text)))}}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := r.apply(cp, Snapshot{}); err != nil {
			b.Fatal(err)
		}
	}
}
