package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	appcore "github.com/solosw/solcode/internal/app"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/session"
)

func TestServerMemoryLimit(t *testing.T) {
	previous := debug.SetMemoryLimit(768 << 20)
	defer debug.SetMemoryLimit(previous)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	t.Setenv("GOMEMLIMIT", "768MiB")
	startServerMemoryManagement(ctx)
	if got := debug.SetMemoryLimit(-1); got != 768<<20 {
		t.Fatalf("overrode explicit limit: %d", got)
	}
	t.Setenv("GOMEMLIMIT", "")
	startServerMemoryManagement(ctx)
	if got := debug.SetMemoryLimit(-1); got != 512<<20 {
		t.Fatalf("default limit: %d", got)
	}
}

func TestPeriodicGC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go periodicGC(ctx)
		synctest.Wait()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		before := stats.NumForcedGC
		for i := uint32(1); i <= 2; i++ {
			time.Sleep(time.Minute)
			synctest.Wait()
			runtime.ReadMemStats(&stats)
			if stats.NumForcedGC < before+i {
				t.Fatal("missing scheduled GC")
			}
		}
		cancel()
		synctest.Wait()
	})
}

func TestNewAppWithSessionFallbackCreatesFreshSession(t *testing.T) {
	cfg := config.Default()
	cfg.APIKey = "test"
	cfg.Session.Enabled = true
	cfg.Session.Persist = true
	cfg.Session.Dir = t.TempDir()
	cfg.Session.DefaultSession = "main"

	first, _, err := newAppWithSessionFallback(cfg)
	if err != nil {
		t.Fatalf("first app: %v", err)
	}
	defer first.Close()

	second, secondCfg, err := newAppWithSessionFallback(cfg)
	if err != nil {
		t.Fatalf("fallback app: %v", err)
	}
	defer second.Close()
	if secondCfg.Session.DefaultSession == "main" {
		t.Fatalf("fallback session = %q, want a new session", secondCfg.Session.DefaultSession)
	}
	if !strings.HasPrefix(secondCfg.Session.DefaultSession, "session-") {
		t.Fatalf("fallback session = %q, want session-*", secondCfg.Session.DefaultSession)
	}
}

func TestPersistsPermissionModeAndEffort(t *testing.T) {
	persistencePath := filepath.Join(t.TempDir(), "settings.local.json")
	if err := config.SaveLocalOverrides(persistencePath, map[string]any{
		"permission_mode": "plan",
		"permissions":     map[string]any{"mode": "plan"},
		"effort":          "high",
	}); err != nil {
		t.Fatalf("save local overrides: %v", err)
	}

	data, err := os.ReadFile(persistencePath)
	if err != nil {
		t.Fatalf("read local overrides: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode local overrides: %v", err)
	}
	if got["permission_mode"] != "plan" || got["effort"] != "high" {
		t.Fatalf("persisted settings = %#v", got)
	}
	permissions, ok := got["permissions"].(map[string]any)
	if !ok || permissions["mode"] != "plan" {
		t.Fatalf("persisted permissions = %#v", got["permissions"])
	}
}

func TestApplyWorkDirOverrideUpdatesDefaultStateDirs(t *testing.T) {
	cfg := config.Default()
	cfg.WorkDir = filepath.Join(t.TempDir(), "old")
	if err := cfg.Normalize(); err != nil {
		t.Fatalf("Normalize() = %v", err)
	}
	newWorkDir := filepath.Join(t.TempDir(), "new")
	applyWorkDirOverride(&cfg, newWorkDir)

	if cfg.Session.Dir != config.DefaultSessionDir(newWorkDir) {
		t.Fatalf("Session.Dir = %q, want %q", cfg.Session.Dir, config.DefaultSessionDir(newWorkDir))
	}
	if cfg.Memory.Path != config.DefaultMemoryPath(newWorkDir) {
		t.Fatalf("Memory.Path = %q, want %q", cfg.Memory.Path, config.DefaultMemoryPath(newWorkDir))
	}
}

func TestApplyWorkDirOverridePreservesCustomStateDirs(t *testing.T) {
	cfg := config.Default()
	cfg.WorkDir = filepath.Join(t.TempDir(), "old")
	customSessionDir := filepath.Join(t.TempDir(), "sessions")
	customMemoryPath := filepath.Join(t.TempDir(), "memory.db")
	cfg.Session.Dir = customSessionDir
	cfg.Memory.Path = customMemoryPath
	applyWorkDirOverride(&cfg, filepath.Join(t.TempDir(), "new"))

	if cfg.Session.Dir != customSessionDir {
		t.Fatalf("Session.Dir = %q, want custom path %q", cfg.Session.Dir, customSessionDir)
	}
	if cfg.Memory.Path != customMemoryPath {
		t.Fatalf("Memory.Path = %q, want custom path %q", cfg.Memory.Path, customMemoryPath)
	}
}

func TestApplyProviderOverridesDirectProvider(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "env-key")
	t.Setenv("ANTHROPIC_BASE_URL", "https://env.example.com")
	cfg := config.Default()
	cfg.Provider = "configured"
	cfg.Providers = []config.ProviderConfig{{
		Name:    "configured",
		APIKey:  "configured-key",
		BaseURL: "https://configured.example.com",
		Models:  []config.ModelConfig{{Name: "default", ID: "configured-model", Default: true}},
	}}
	if err := cfg.Normalize(); err != nil {
		t.Fatalf("Normalize() = %v", err)
	}

	overrides := providerOverrides{apiKey: "cli-key", baseURL: "http://127.0.0.1:8080", apiFormat: "openai"}
	if err := applyProviderOverrides(&cfg, overrides); err != nil {
		t.Fatalf("applyProviderOverrides() = %v", err)
	}
	if cfg.Provider != "" || len(cfg.Providers) != 0 {
		t.Fatalf("providers not cleared: provider=%q providers=%d", cfg.Provider, len(cfg.Providers))
	}
	if cfg.APIKey != "cli-key" || cfg.BaseURL != "http://127.0.0.1:8080" {
		t.Fatalf("APIKey=%q BaseURL=%q, want CLI values", cfg.APIKey, cfg.BaseURL)
	}
	if cfg.APIFormat != "openai" {
		t.Fatalf("APIFormat = %q, want openai", cfg.APIFormat)
	}
	if cfg.Model == "" {
		t.Fatal("Model must stay set for the direct provider path")
	}

	cfg.APIKey = ""
	cfg.BaseURL = "https://remote.example.com/v1"
	if err := cfg.ValidateModelRuntime(); err == nil {
		t.Fatal("missing credentials must fail the runtime preflight")
	}
	cfg.APIKey = "cli-key"
	if err := cfg.ValidateModelRuntime(); err != nil {
		t.Fatalf("ValidateModelRuntime() = %v", err)
	}
}

func TestProviderOverrideArgsCarriedToBackendStart(t *testing.T) {
	overrides := providerOverrides{apiKey: "k", baseURL: "http://127.0.0.1:8080", apiFormat: "responses"}
	args := backendStartArgs("/tmp/settings.json", 30*time.Second, 12, overrides)
	joined := strings.Join(args, " ")
	for _, want := range []string{"--api-key k", "--base-url http://127.0.0.1:8080", "--api-format responses", "--backend", "--config /tmp/settings.json"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("backend args %q missing %q", joined, want)
		}
	}
	if empty := (providerOverrides{}); empty.set() {
		t.Fatal("empty overrides must report unset")
	}
}

func TestConversationContextWithoutTimeoutHasNoDeadline(t *testing.T) {
	ctx, cancel := conversationContext(0)
	defer cancel()
	if _, ok := ctx.Deadline(); ok {
		t.Fatal("timeout=0 should create a context without a deadline")
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("new context error = %v", err)
	}
}

func TestConversationContextWithTimeoutHasDeadline(t *testing.T) {
	ctx, cancel := conversationContext(time.Minute)
	defer cancel()
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("positive timeout should create a context with a deadline")
	}
}

func TestSanitizedSessionPersistsRewrittenSummary(t *testing.T) {
	ctx := context.Background()
	store := session.NewFileStore(t.TempDir())
	manager := session.NewManager(store, "main")
	current := session.NewSession("main", t.TempDir(), "test-model")
	current.Summary = strings.Join([]string{
		"Session summary:",
		"user: 继续",
		"var b strings.Builder",
		"assistant: 我继续直接修，先把 **build/test 断点** 和 **旧 session summary 去污入口** 一起收掉。",
		"Compacted session file modifications: internal/anthropic/messages.go: edited; internal/app/app.go: edited; internal/app/app.go: edited; internal/engine/engine.go: edited; internal/engine/engine.go: edited.",
		"Compacted session validation/build commands run: \"); idx >= 0 {.",
		"files := dedupeSummaryLines(append(append(priorityFiles, toolFileHints...), extractRelevantPriorHints(priorHints, []string{\"files\", \"code sections\", \"file modifications\"})...))",
		"item.ID = strings.TrimSuffix(entry.Name(), \".json\")",
		"[ ] Add regression tests stored memory self-healing retrieval (pending)",
		"@@ -810,7 +810,9 @@",
		"currentWork = []string{primary}",
		"internal/memory/sanitize.go",
		"internal/memory/memory.go",
		"internal/memory/manager.go",
		"internal/memory/sanitize_test.go",
		"internal/app/app.go",
		"unit_tests/memory_summary_test.go",
	}, "\n")
	if err := manager.Save(ctx, current); err != nil {
		t.Fatalf("save polluted session: %v", err)
	}

	application := &appcore.App{Sessions: manager}
	cfg := config.Default()
	cfg.WorkDir = current.Metadata.WorkDir
	cfg.Model = "test-model"

	loaded, err := manager.LoadOrCreate(ctx, "main", cfg.WorkDir, cfg.Model)
	if err != nil {
		t.Fatalf("load polluted session: %v", err)
	}
	if !application.SanitizeLoadedSession(loaded) {
		t.Fatal("expected polluted summary to be sanitized")
	}
	if err := manager.Save(ctx, loaded); err != nil {
		t.Fatalf("save sanitized session: %v", err)
	}
	for _, want := range []string{
		"Compacted session file modifications:",
		"internal/anthropic/messages.go: edited",
		"internal/app/app.go: edited",
		"internal/engine/engine.go: edited",
		"internal/memory/sanitize.go",
		"internal/memory/memory.go",
		"internal/memory/manager.go",
		"internal/memory/sanitize_test.go",
		"internal/app/app.go",
		"unit_tests/memory_summary_test.go",
	} {
		if !strings.Contains(loaded.Summary, want) {
			t.Fatalf("expected sanitized loaded summary to contain %q, got:\n%s", want, loaded.Summary)
		}
	}
	for _, unwanted := range []string{
		"Session summary:",
		"user: 继续",
		"var b strings.Builder",
		"assistant: 我继续",
		"Compacted session validation/build commands run: \"); idx >= 0 {.",
		"files := dedupeSummaryLines",
		"item.ID = strings.TrimSuffix",
		"[ ] Add regression tests stored memory self-healing retrieval (pending)",
		"@@ -810,7 +810,9 @@",
		"currentWork = []string{primary}",
	} {
		if strings.Contains(loaded.Summary, unwanted) {
			t.Fatalf("did not expect %q in sanitized loaded summary:\n%s", unwanted, loaded.Summary)
		}
	}
	if strings.Contains(loaded.Summary, "internal/app/app.go: edited; internal/app/app.go: edited") {
		t.Fatalf("expected duplicated app.go entries to collapse, got:\n%s", loaded.Summary)
	}

	reloaded, err := manager.LoadOrCreate(ctx, "main", current.Metadata.WorkDir, "test-model")
	if err != nil {
		t.Fatalf("reload persisted session: %v", err)
	}
	if reloaded.Summary != loaded.Summary {
		t.Fatalf("expected sanitized summary to persist to disk\nloaded:\n%s\nreloaded:\n%s", loaded.Summary, reloaded.Summary)
	}
}
