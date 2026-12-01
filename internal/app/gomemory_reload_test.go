package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/solosw/solcode/internal/config"
)

func TestMemoryReloadUsesNewDatabasePathWithoutRemovingOldDatabase(t *testing.T) {
	workDir := t.TempDir()
	oldPath := filepath.Join(t.TempDir(), "old", "memory.db")
	newPath := filepath.Join(t.TempDir(), "new", "memory.db")
	cfg := config.Default()
	cfg.WorkDir = workDir
	cfg.Memory.Enabled = true
	cfg.Memory.Path = oldPath
	cfg.Session.Enabled = false
	disabled := false
	cfg.CodeGraph.Enabled = &disabled
	app, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	oldRuntime := app.memory
	if oldRuntime == nil || oldRuntime.path != oldPath {
		t.Fatalf("initial runtime = %#v", oldRuntime)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatal(err)
	}

	next := cfg
	next.Memory.Path = newPath
	if err := next.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := app.ReloadFeatures(next, nil); err != nil {
		t.Fatal(err)
	}
	if app.memory == oldRuntime || app.memory == nil || app.memory.path != newPath {
		t.Fatalf("reloaded runtime = %#v", app.memory)
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("old database was removed: %v", err)
	}
}
