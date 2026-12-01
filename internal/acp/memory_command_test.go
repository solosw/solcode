package acp

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/tool"
)

func TestACPMemoryCommandSavesProcedure(t *testing.T) {
	database := filepath.Join(t.TempDir(), "memory.db")
	client := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config {
		cfg.Memory.Enabled = true
		cfg.Memory.Path = database
		return cfg
	}, nil)
	mustCall(t, client, MethodInitialize, map[string]any{"protocolVersion": 1})
	var created SessionNewResult
	if err := json.Unmarshal(mustCall(t, client, MethodSessionNew, map[string]any{"cwd": t.TempDir()}), &created); err != nil {
		t.Fatal(err)
	}
	sess := client.server.getSession(created.SessionID)
	handled, stop, err := client.server.handleSlashCommand(t.Context(), sess, "/memory save-procedure 发布前检查版本与测试。")
	if err != nil || !handled || stop != StopReasonEndTurn {
		t.Fatalf("handled=%v stop=%s error=%v", handled, stop, err)
	}
	result, err := sess.application.ReadMemory(t.Context(), tool.MemoryReadRequest{SessionID: sess.persistID(), WorkDir: sess.workDir, Kind: "procedure", Query: "发布前"})
	if err != nil || len(result.Entries) != 1 || result.Entries[0].OtherSession {
		t.Fatalf("result=%+v error=%v", result, err)
	}
	if !isBuiltinSlashCommand("memory") {
		t.Fatal("memory command missing")
	}
	found := false
	for _, entry := range availableCommands() {
		if entry.Name == "memory" {
			found = true
		}
	}
	if !found {
		t.Fatal("memory command not advertised")
	}
}
