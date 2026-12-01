package app

import (
	"encoding/json"
	"testing"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/tool"
)

func TestMemoryToolRegistrationAndNewStore(t *testing.T) {
	cfg := config.Default()
	cfg.WorkDir = t.TempDir()
	cfg.Session.Dir = t.TempDir()
	cfg.Memory.Enabled = false
	cfg.KnowledgeGraph.Enabled = false
	disabled := false
	cfg.CodeGraph.Enabled = &disabled
	cfg.Memory.Organizer.Enabled = false
	application, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer application.Close()
	var schema string
	for _, enabled := range []bool{false, true, false} {
		if enabled != cfg.Memory.Enabled {
			cfg.Memory.Enabled = enabled
			if err := application.ReloadFeatures(cfg, nil); err != nil {
				t.Fatal(err)
			}
		}
		entry := application.Tools.Find(tool.WriteMemoryToolName)
		if entry == nil {
			t.Fatalf("WriteMemory missing with enabled=%v", enabled)
		}
		raw, _ := json.Marshal(entry.InputSchema())
		if schema != "" && schema != string(raw) {
			t.Fatal("memory toggle changed WriteMemory schema")
		}
		schema = string(raw)
		if application.Tools.Find("WriteSessionMemory") != nil {
			t.Fatal("legacy session-memory writer is registered")
		}
		input, _ := json.Marshal(map[string]string{"memory": "Use Go tests.", "kind": "fact"})
		result, err := entry.Invoke(t.Context(), &tool.UseContext{SessionID: "s1", WorkDir: cfg.WorkDir}, input)
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError == enabled {
			t.Fatalf("write enabled=%v result=%+v", enabled, result)
		}
		if enabled {
			items, err := application.memory.store.List(t.Context(), gomemory.Partition{Scope: application.memory.scope(cfg.WorkDir, "s1", semanticLayer), Layer: semanticLayer})
			if err != nil || len(items) != 1 {
				t.Fatalf("new-store records=%+v err=%v", items, err)
			}
		}
	}
	cfg.Memory.Enabled = true
	cfg.Memory.Organizer = config.OrganizerConfig{Enabled: true, Runtime: "api", Model: "summary", APIKey: "test-key", BaseURL: "http://127.0.0.1:1/v1"}
	if err := application.ReloadFeatures(cfg, nil); err != nil {
		t.Fatal(err)
	}
	if application.Tools.Find(tool.WriteMemoryToolName) != nil {
		t.Fatal("organizer should own memory writes")
	}
	cfg.Memory.Organizer.Enabled = false
	if err := application.ReloadFeatures(cfg, nil); err != nil {
		t.Fatal(err)
	}
	if application.Tools.Find(tool.WriteMemoryToolName) == nil {
		t.Fatal("WriteMemory not restored")
	}
}
