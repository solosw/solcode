package config

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func embeddingStartupFile(t *testing.T, endpoint, embedding string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	raw := `{"provider":"p","model":"chat","providers":[{"name":"p","base_url":` + strconv.Quote(endpoint) + `,"api_key":"probe-key","api_format":"openai","models":[{"name":"chat","id":"chat"}]}],"memory":{"embedding":` + embedding + `}}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEmbeddingStartupProbeFallbackAndRuntimeState(t *testing.T) {
	var probes []string
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method == "GET" {
			_, _ = w.Write([]byte(`{"data":[{"id":"chat"},{"id":"gpt-image-2"},{"id":"text-embedding-a"},{"id":"text-embedding-b"},{"id":"text-embedding-c"}]}`))
			return
		}
		if r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "Bearer probe-key" {
			t.Error("wrong embedding endpoint or credentials")
		}
		var payload struct {
			Model, Input string
			Dimensions   int
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if payload.Input != "solcode embedding compatibility check" || payload.Dimensions != 2 {
			t.Errorf("unexpected probe: %+v", payload)
		}
		probes = append(probes, payload.Model)
		if payload.Model == "text-embedding-a" {
			http.Error(w, "unsupported", 400)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.5,1]}]}`))
	}))
	defer server.Close()
	path := embeddingStartupFile(t, server.URL, `{"dimensions":2}`)
	cfg, err := LoadForStartup(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.EmbeddingEnabled() || cfg.Memory.Embedding.Model != "text-embedding-b" || strings.Join(probes, ",") != "text-embedding-a,text-embedding-b" {
		t.Fatalf("fallback failed: model=%s enabled=%v probes=%v", cfg.Memory.Embedding.Model, cfg.EmbeddingEnabled(), probes)
	}
	before := calls.Load()
	for range 2 {
		if err := cfg.Normalize(); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err = cfg.WithModel("chat")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = cfg.WithProvider("p")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != before || !cfg.EmbeddingEnabled() {
		t.Fatal("local normalization lost verification or made requests")
	}
	cfg.Memory.Embedding.TimeoutSec = 42
	raw, err := json.Marshal(cfg.Memory.Embedding)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "enabled") || strings.Contains(string(raw), "probe-key") || strings.Contains(string(raw), "text-embedding") || !strings.Contains(string(raw), `"timeout_sec":42`) {
		t.Fatalf("automatic fields persisted: %s", raw)
	}
	var restored EmbeddingConfig
	if err := json.Unmarshal(raw, &restored); err != nil || restored.Enabled || restored.enabledSet {
		t.Fatalf("automatic roundtrip=%+v err=%v", restored, err)
	}
	cfg.Memory.Embedding.Enabled = false
	raw, _ = json.Marshal(cfg.Memory.Embedding)
	if !strings.Contains(string(raw), `"enabled":false`) {
		t.Fatalf("opt out omitted: %s", raw)
	}
	for range 2 {
		if err := cfg.Normalize(); err != nil {
			t.Fatal(err)
		}
		if cfg.EmbeddingEnabled() {
			t.Fatal("manual opt-out reverted")
		}
	}
	var disabled EmbeddingConfig
	if err := json.Unmarshal(raw, &disabled); err != nil || !disabled.enabledSet || disabled.Enabled {
		t.Fatalf("opt-out reload failed: %s %v", raw, err)
	}
	// Load is deliberately local even when a provider catalog is available.
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != before {
		t.Fatal("ordinary Load sent requests")
	}
}

func TestEmbeddingStartupManualSettingsAndOptOut(t *testing.T) {
	for _, tc := range []struct {
		name, settings string
		probes         int
		enabled        bool
	}{
		{"absent", `{}`, 1, true},
		{"explicit true", `{"enabled":true}`, 1, true},
		{"explicit false", `{"enabled":false}`, 0, false},
		{"manual api", `{"enabled":true,"model":"manual","base_url":"https://manual.invalid/v1","api_key":"manual"}`, 0, true},
		{"manual local", `{"enabled":false,"type":"gguf","model":"model.gguf"}`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					_, _ = w.Write([]byte(`{"data":[{"id":"text-embedding-small"}]}`))
					return
				}
				probes.Add(1)
				_, _ = w.Write([]byte(`{"data":[{"embedding":[1]}]}`))
			}))
			defer server.Close()
			cfg, err := LoadForStartup(t.Context(), embeddingStartupFile(t, server.URL, tc.settings))
			if err != nil {
				t.Fatal(err)
			}
			if int(probes.Load()) != tc.probes || cfg.EmbeddingEnabled() != tc.enabled {
				t.Fatalf("probes=%d enabled=%v", probes.Load(), cfg.EmbeddingEnabled())
			}
			if tc.name == "manual api" && cfg.Memory.Embedding.Model != "manual" {
				t.Fatal("manual model overwritten")
			}
			if tc.name == "explicit false" {
				raw, _ := json.Marshal(cfg.Memory.Embedding)
				if !strings.Contains(string(raw), `"enabled":false`) {
					t.Fatalf("opt-out not persisted: %s", raw)
				}
			}
		})
	}
}

func TestEmbeddingProbeRejectsInvalidVectors(t *testing.T) {
	for _, tc := range []struct {
		name, body         string
		status, dimensions int
	}{
		{"empty data", `{"data":[]}`, 200, 0},
		{"empty vector", `{"data":[{"embedding":[]}]}`, 200, 0},
		{"zero vector", `{"data":[{"embedding":[0,0]}]}`, 200, 0},
		{"null value", `{"data":[{"embedding":[1,null]}]}`, 200, 0},
		{"bool value", `{"data":[{"embedding":[true]}]}`, 200, 0},
		{"quoted number", `{"data":[{"embedding":["1"]}]}`, 200, 0},
		{"NaN", `{"data":[{"embedding":[NaN]}]}`, 200, 0},
		{"overflow", `{"data":[{"embedding":[1e100]}]}`, 200, 0},
		{"wrong dimension", `{"data":[{"embedding":[1]}]}`, 200, 2},
		{"extra vector", `{"data":[{"embedding":[1]},{"embedding":[2]}]}`, 200, 0},
		{"API error", `{"error":{"message":"failed"},"data":[{"embedding":[1]}]}`, 200, 0},
		{"bad json", `{`, 200, 0},
		{"trailing json", `{"data":[{"embedding":[1]}]} {}`, 200, 0},
		{"http failure", `{"data":[{"embedding":[1]}]}`, 500, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			candidate := automaticCandidate{provider: ProviderConfig{BaseURL: server.URL, APIKey: "key"}, model: ModelConfig{ID: "text-embedding-test"}}
			if probeEmbedding(t.Context(), server.Client(), candidate, tc.dimensions) {
				t.Fatal("invalid response accepted")
			}
		})
	}
}

func TestEmbeddingStartupFailuresStayDisabledAndCancel(t *testing.T) {
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_, _ = w.Write([]byte(`{"data":[{"id":"text-embedding-small"}]}`))
			return
		}
		probes.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0]}]}`))
	}))
	defer server.Close()
	cfg, err := LoadForStartup(t.Context(), embeddingStartupFile(t, server.URL, `{}`))
	if err != nil {
		t.Fatal(err)
	}
	if probes.Load() != 1 || cfg.EmbeddingEnabled() {
		t.Fatal("failed probe enabled embeddings")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := probes.Load()
	started := time.Now()
	cfg.verifyAutomaticEmbedding(ctx)
	if probes.Load() != before || time.Since(started) > time.Second {
		t.Fatal("canceled discovery made requests or blocked")
	}
}
