package workflowui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/workflow"
)

// This exercises the same callbacks the real binary wires up: the settings POST
// persists through SaveLocalOverrides and then reloads, so the round trip
// through disk is covered rather than just the in-memory config mutation.
func TestSettingsPersistFeaturesThroughDisk(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.local.json")

	stored := config.Default()
	stored.WorkDir = dir
	if err := stored.Normalize(); err != nil {
		t.Fatal(err)
	}

	// apply mirrors cmd/solcode's ApplySettings: persist a nested object, then
	// adopt the new config.
	apply := func(next config.Config) error {
		if err := config.SaveLocalOverrides(settingsPath, map[string]any{
			"permissions":  map[string]any{"bypass_subagents": next.Permissions.BypassSubagents},
			"computer_use": map[string]any{"enabled": next.ComputerUse.Enabled, "backend": next.ComputerUse.Backend, "binary": next.ComputerUse.Binary},
			"jev": map[string]any{
				"enabled":              next.Jev.Enabled,
				"type":                 next.Jev.Type,
				"base_url":             next.Jev.BaseURL,
				"api_key":              next.Jev.APIKey,
				"api_key_env":          next.Jev.APIKeyEnv,
				"model":                next.Jev.Model,
				"model_dir":            next.Jev.ModelDir,
				"dtype":                next.Jev.DType,
				"engine":               next.Jev.Engine,
				"ort_lib":              next.Jev.ORTLib,
				"timeout_sec":          next.Jev.TimeoutSec,
				"route_min_confidence": next.Jev.RouteMinConfidence,
				"routing":              next.Jev.Routing,
				"guardrail":            next.Jev.Guardrail,
			},
			"ort": map[string]any{
				"gpu":            next.ORT.GPU,
				"cuda_device_id": next.ORT.CudaDeviceID,
			},
			"memory": map[string]any{
				"enabled": next.Memory.Enabled,
				"path":    next.Memory.Path,
				"embedding": map[string]any{
					"enabled":     next.Memory.Embedding.Enabled,
					"type":        next.Memory.Embedding.Type,
					"base_url":    next.Memory.Embedding.BaseURL,
					"api_key":     next.Memory.Embedding.APIKey,
					"api_key_env": next.Memory.Embedding.APIKeyEnv,
					"model":       next.Memory.Embedding.Model,
					"model_path":  next.Memory.Embedding.ModelPath,
					"timeout_sec": next.Memory.Embedding.TimeoutSec,
					"dimensions":  next.Memory.Embedding.Dimensions,
				},
			},
		}); err != nil {
			return err
		}
		stored = next
		return nil
	}

	srv, url, err := Start(Config{
		WorkDir: dir,
		List:    func() []workflow.Definition { return nil },
		Save: func(def workflow.Definition, scope workflow.SaveScope, layout *workflow.Layout) (string, error) {
			return "", nil
		},
		Settings:      func() config.Config { return stored },
		ApplySettings: apply,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	raw, _ := json.Marshal(map[string]any{
		"bypass_subagents_enabled": true,
		"computer_use_enabled":     true,
		"jev_enabled":              true,
		"jev_api_key":              "ts_persisted",
		"jev_base_url":             "https://api.typesafe.ai",
		"jev_model":                "jev-latest",
		"jev_timeout_sec":          30,
		"jev_route_min_confidence": 0.7,
		"jev_routing":              true,
		"jev_guardrail":            true,
		"ort_gpu":                  true,
		"ort_cuda_device_id":       1,
		"memory_enabled":           true,
		"memory_path":              filepath.Join(dir, "custom", "memory.db"),
		"embedding_enabled":        true,
		"embedding_type":           "api",
		"embedding_api_key":        "emb_persisted",
		"embedding_base_url":       "https://api.openai.com/v1",
		"embedding_model":          "text-embedding-3-small",
		"embedding_timeout_sec":    30,
		"embedding_dimensions":     1536,
	})
	res, err := http.Post(url+"/api/settings", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}

	// The settings file must now contain the feature blocks, nested as written.
	fileRaw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read persisted settings: %v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal(fileRaw, &persisted); err != nil {
		t.Fatal(err)
	}
	permissions, ok := persisted["permissions"].(map[string]any)
	if !ok || permissions["bypass_subagents"] != true {
		t.Fatalf("persisted permissions = %#v", persisted["permissions"])
	}
	cu, ok := persisted["computer_use"].(map[string]any)
	if !ok || cu["enabled"] != true {
		t.Fatalf("persisted computer_use = %#v", persisted["computer_use"])
	}
	jev, ok := persisted["jev"].(map[string]any)
	if !ok {
		t.Fatalf("persisted jev = %#v", persisted["jev"])
	}
	if jev["enabled"] != true || jev["routing"] != true || jev["guardrail"] != true {
		t.Fatalf("persisted jev = %#v", jev)
	}
	if jev["api_key"] != "ts_persisted" {
		t.Fatalf("persisted api key = %v", jev["api_key"])
	}

	// Loading the file back must produce a Jev that is actually live, which is
	// the check that the config key is parsed and not silently ignored.
	reloaded, err := config.Load(settingsPath)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !reloaded.Permissions.BypassSubagents {
		t.Fatal("reloaded bypass sub-agents should be enabled")
	}
	if !reloaded.ComputerUseEnabled() {
		t.Fatal("reloaded ComputerUse should be enabled")
	}
	if !reloaded.JevEnabled() {
		t.Fatalf("reloaded Jev should be active: %+v", reloaded.Jev)
	}
	if !reloaded.Jev.Routing || !reloaded.Jev.Guardrail {
		t.Fatalf("reloaded jev subsystems = %+v", reloaded.Jev)
	}
	if reloaded.Jev.TimeoutSec != 30 || reloaded.Jev.RouteMinConfidence != 0.7 {
		t.Fatalf("reloaded jev = %+v", reloaded.Jev)
	}
	if _, ok := persisted["ort"]; ok {
		t.Fatal("obsolete ORT block persisted")
	}
	if !reloaded.Memory.Enabled || reloaded.Memory.Path != filepath.Join(dir, "custom", "memory.db") {
		t.Fatalf("reloaded memory = %+v", reloaded.Memory)
	}
	get, err := http.Get(url + "/api/settings")
	if err != nil {
		t.Fatal(err)
	}
	defer get.Body.Close()
	var view settingsResponse
	if err := json.NewDecoder(get.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if !view.MemoryEnabled || view.MemoryPath != reloaded.Memory.Path {
		t.Fatalf("memory settings view = enabled %v, path %q", view.MemoryEnabled, view.MemoryPath)
	}
	if !reloaded.EmbeddingEnabled() {
		t.Fatalf("reloaded Embedding should be active: %+v", reloaded.Memory.Embedding)
	}
	if reloaded.Memory.Embedding.Model != "text-embedding-3-small" || reloaded.Memory.Embedding.APIKey != "emb_persisted" {
		t.Fatalf("reloaded embedding = %+v", reloaded.Memory.Embedding)
	}
	emb, ok := persisted["embedding"].(map[string]any)
	if !ok {
		if mem, mok := persisted["memory"].(map[string]any); mok {
			emb, ok = mem["embedding"].(map[string]any)
		}
	}
	if !ok || emb["enabled"] != true {
		t.Fatalf("persisted embedding = %#v", persisted["embedding"])
	}
	if emb["api_key"] != "emb_persisted" {
		t.Fatalf("persisted embedding api key = %v", emb["api_key"])
	}
}
