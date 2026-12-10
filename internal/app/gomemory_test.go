package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/tool"

	gomemory "github.com/solosw/gomemory"
)

func TestMemoryFailureDoesNotRejectStartupOrReload(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := config.Default()
	cfg.WorkDir, cfg.Session.Dir = t.TempDir(), t.TempDir()
	cfg.Memory.Enabled = true
	cfg.Memory.Embedding.Enabled = false
	cfg.Memory.Organizer.Enabled = false
	cfg.KnowledgeGraph.Enabled, cfg.Jev.Enabled, cfg.ComputerUse.Enabled = false, false, false
	disabled := false
	cfg.CodeGraph.Enabled = &disabled
	badPath := filepath.Join(t.TempDir(), "memory.db")
	original := []byte("invalid sqlite database; preserve this file")
	if err := os.WriteFile(badPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	cfg.Memory.Path = badPath
	var notices []string
	a, err := New(cfg, WithStatusCallback(func(message string) { notices = append(notices, message) }))
	if err != nil {
		t.Fatalf("memory failure rejected startup: %v", err)
	}
	defer a.Close()
	if a.memory != nil || !a.Config.Memory.Enabled || a.Engine == nil {
		t.Fatal("memory failure did not leave a usable app and configured preference")
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "open memory database") {
		t.Fatalf("missing memory failure status: %v", notices)
	}
	cfg.Memory.Path = filepath.Join(t.TempDir(), "recovered.db")
	if err := a.ReloadFeatures(cfg, nil); err != nil || a.memory == nil {
		t.Fatalf("memory retry failed: %v", err)
	}
	if _, err := a.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: "remember recovery", Kind: "fact"}); err != nil {
		t.Fatal(err)
	}
	cfg.Memory.Path = badPath
	if err := a.ReloadFeatures(cfg, nil); err != nil {
		t.Fatalf("memory failure rejected settings reload: %v", err)
	}
	if a.memory != nil || len(notices) != 2 {
		t.Fatalf("failed reload left stale memory or no notice: %v", notices)
	}
	data, err := os.ReadFile(badPath)
	if err != nil || string(data) != string(original) {
		t.Fatalf("failed memory file was modified: %q, %v", data, err)
	}
	if _, err := a.ReadMemory(t.Context(), tool.MemoryReadRequest{}); err == nil {
		t.Fatal("unavailable memory should report an error to explicit reads")
	}
}

func TestGomemoryRuntimeSeparatesSessionWorkingSetAndPersistsProjectFacts(t *testing.T) {
	workDir := t.TempDir()
	database := filepath.Join(t.TempDir(), "memory.db")
	runtime, err := openMemoryRuntimeAt(t.Context(), workDir, database)
	if err != nil {
		t.Fatal(err)
	}
	workingA := runtime.scope(workDir, "session-a", workingLayer)
	workingB := runtime.scope(workDir, "session-b", workingLayer)
	semantic := runtime.scope(workDir, "session-a", semanticLayer)
	if _, err := runtime.remember(t.Context(), workingLayer, workingA, gomemory.KindRaw, "session A only", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.remember(t.Context(), semanticLayer, semantic, gomemory.KindPreference, "prefers Go", nil, []gomemory.SourceRef{{ID: "session-a", Role: "session"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := runtime.recall(t.Context(), workingLayer, workingB, "session", 5); err != nil || len(got) != 0 {
		t.Fatalf("other session working set leaked: items=%v err=%v", got, err)
	}
	if err := runtime.close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := openMemoryRuntimeAt(t.Context(), workDir, database)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.close()
	got, err := reopened.recall(t.Context(), semanticLayer, semantic, "Go", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Content != "prefers Go" {
		t.Fatalf("semantic persistence failed: %#v", got)
	}
}
