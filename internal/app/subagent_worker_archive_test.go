package app

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/contextcompression"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/scion"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/tool"
)

func TestNativeSubagentRunnerPreservesColdArchiveAfterExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses inline archives")
	}
	cfg := workerAgent(t)
	sourceDir := t.TempDir()
	archive := contextcompression.New()
	archive.NextMessage, archive.NextBlock = 1, 1
	archive.Sources = []contextcompression.Entry{{Ref: "m1", Message: sdk.NewUserMessage(sdk.NewTextBlock(strings.Repeat("original evidence ", 8192)))}}
	archive.Blocks = []contextcompression.Block{{Ref: "b1", Summary: "previous evidence", Children: []string{"m1"}}}
	archive.Active = []string{"b1"}
	store := session.NewFileStore(sourceDir)
	if err := store.Save(t.Context(), &session.Session{Metadata: session.Metadata{ID: "source"}, Compression: archive}); err != nil {
		t.Fatal(err)
	}
	cold, err := store.Load(t.Context(), "source")
	if err != nil {
		t.Fatal(err)
	}
	messages, err := cold.Compression.Messages()
	if err != nil {
		t.Fatal(err)
	}
	snapshot := agent.Snapshot{Compression: cold.Compression, Messages: messages}
	cfg.ParentContext = snapshot
	runner := newTestSubagentRunner(t, func() (scion.WorkerInit, error) {
		init := workerTestInit()
		for _, candidate := range tool.ContextTools(nil) {
			init.Tools = append(init.Tools, tool.ToolInfo{Name: candidate.Name(), Description: candidate.Description(), Parameters: candidate.InputSchema()})
		}
		return init, nil
	}, func(context.Context, agent.AgentConfig, engine.ToolCall, *tool.UseContext) engine.ToolResult {
		return engine.ToolResult{Content: tool.Result("use path A")}
	}, nil, nil)
	var saved agent.Checkpoint
	checkpoints := 0
	result := runner.RunSession(t.Context(), agent.SessionRequest{Config: cfg, Snapshot: snapshot, Save: func(cp agent.Checkpoint) error {
		checkpoints++
		if cp.Compression == nil || len(cp.Compression.Sources) == 0 || len(cp.Compression.Sources[0].Message.Content) != 0 {
			t.Error("checkpoint eagerly decoded or lost the cold archive")
		}
		saved = cp
		return nil
	}})
	if result.Error != "" || result.Output != "worker complete" || checkpoints < 2 {
		t.Fatalf("run result=%+v checkpoints=%d", result, checkpoints)
	}
	// The worker and its temporary directory have gone; the retained inode still
	// supplies complete evidence for future persistence and explicit decompression.
	saved.Compression.Active = []string{"m1"}
	evidence, err := saved.Compression.Messages()
	if err != nil || len(evidence) != 1 || !strings.Contains(contextcompression.Text(evidence[0]), "original evidence") {
		t.Fatalf("evidence lost after worker exit: %v", err)
	}
	destination := session.NewFileStore(filepath.Join(t.TempDir(), "durable"))
	if err := destination.Save(t.Context(), &session.Session{Metadata: session.Metadata{ID: "saved"}, Compression: saved.Compression, Messages: saved.Messages}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sourceDir, "source.json")); err != nil {
		t.Fatal(err)
	}
}
