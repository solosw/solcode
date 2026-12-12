package app

import (
	"path/filepath"
	"strings"
	"testing"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/session"
)

func newTestMemoryRuntime(t *testing.T, workDir string) *memoryRuntime {
	t.Helper()
	runtime, err := openMemoryRuntimeAt(t.Context(), workDir, filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := runtime.close(); err != nil {
			t.Errorf("close memory: %v", err)
		}
	})
	return runtime
}

func TestRetrieveTurnMemoryHonorsCrossSessionConsent(t *testing.T) {
	work := t.TempDir()
	runtime := newTestMemoryRuntime(t, work)
	ids := map[string]string{}
	for _, entry := range []struct{ sessionID, content string }{
		{"main", "Project Go tests use table-driven fixtures."},
		{"other", "Project Go tests include foreign-session benchmarks."},
	} {
		record, err := runtime.remember(t.Context(), semanticLayer, runtime.scope(work, entry.sessionID, semanticLayer), gomemory.KindFact, entry.content, nil, []gomemory.SourceRef{{ID: entry.sessionID, Role: "session"}})
		if err != nil {
			t.Fatal(err)
		}
		ids[entry.sessionID] = record.Ref.ID
	}
	application := &App{Config: config.Config{WorkDir: work, Memory: config.MemoryConfig{Enabled: true}}, memory: runtime}
	current := session.NewSession("main", work, "test-model")
	for _, allowed := range []bool{false, true} {
		current.Metadata.CrossSessionMemory = &allowed
		items, err := application.retrieveNewSessionMemoryContext(t.Context(), "Go tests", current, false)
		if err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		for _, item := range items {
			text.WriteString(item.Source)
		}
		if !strings.Contains(text.String(), ids["main"]) {
			t.Fatalf("own memory missing: %#v", items)
		}
		if got := strings.Contains(text.String(), ids["other"]); got != allowed {
			t.Fatalf("cross-session allowed=%v, items=%#v", allowed, items)
		}
	}
}

func TestRetrieveTurnMemoryEmptyStore(t *testing.T) {
	work := t.TempDir()
	application := &App{Config: config.Config{WorkDir: work, Memory: config.MemoryConfig{Enabled: true}}, memory: newTestMemoryRuntime(t, work)}
	current := session.NewSession("empty", work, "test-model")
	items, err := application.retrieveNewSessionMemoryContext(t.Context(), "Go tests", current, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("items = %#v", items)
	}
}

func TestRetrieveTurnMemoryDisabledClearsBootstrap(t *testing.T) {
	work := t.TempDir()
	application := &App{Config: config.Config{WorkDir: work}, memory: newTestMemoryRuntime(t, work)}
	current := session.NewSession("main", work, "test-model")
	current.Metadata.MemoryBootstrapPending = true
	items, err := application.retrieveNewSessionMemoryContext(t.Context(), "Go tests", current, true)
	if err != nil || len(items) != 0 {
		t.Fatalf("items=%#v err=%v", items, err)
	}
	if current.Metadata.MemoryBootstrapPending {
		t.Fatal("bootstrap pending was not cleared")
	}
}
