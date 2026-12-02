package config

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAutomaticServicesFromStartupCatalog(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_BASE_URL", "")
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path == "/v1/embeddings" && r.Method == "POST" {
			_, _ = w.Write([]byte(`{"data":[{"embedding":[1,0.5]}]}`))
			return
		}
		if r.URL.Path != "/v1/models" || r.Method != "GET" {
			t.Errorf("unexpected probe: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer key" {
			t.Error("missing credentials")
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-chat"},{"id":"gpt-cheap","pricing":{"prompt":"0.000001","completion":"0.000002"}},{"id":"gemini-cheapest","pricing":{"prompt":"0.0000001","completion":"0.0000002"}},{"id":"gpt-image-2"},{"id":"text-embedding-3-small"},{"id":"vision-only","input_modalities":["image","text"]}]}`))
	}))
	defer server.Close()
	path := writeDiscoveryConfig(t, []ProviderConfig{{Name: "p", APIFormat: "openai", BaseURL: server.URL, APIKey: "key", Models: []ModelConfig{{Name: "main", ID: "deepseek-chat"}}}}, "main")
	cfg, err := LoadForStartup(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d; want one catalog read and one embedding probe", calls)
	}
	if !cfg.ComputerUseEnabled() || !cfg.OrganizerEnabled() || cfg.Memory.Organizer.Model != "gemini-cheapest" {
		t.Fatalf("defaults/price selection: %+v", cfg.Memory.Organizer)
	}
	if !cfg.ImageEnabled() || cfg.Image.Model != "gpt-image-2" || cfg.Image.BaseURL != server.URL+"/v1" {
		t.Fatalf("image = %+v", cfg.Image)
	}
	if cfg.Memory.Embedding.Model != "text-embedding-3-small" || !cfg.EmbeddingEnabled() {
		t.Fatalf("embedding switch changed: %+v", cfg.Memory.Embedding)
	}
	for i := 0; i < 2; i++ {
		if err := cfg.Normalize(); err != nil {
			t.Fatal(err)
		}
		if cfg.Memory.Organizer.Model != "gemini-cheapest" || cfg.Image.Model != "gpt-image-2" {
			t.Fatal("Normalize lost automatic selection")
		}
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, transient := range []string{"gemini-cheapest", "gpt-image-2", "text-embedding-3-small"} {
		if strings.Contains(string(encoded), transient) {
			t.Fatalf("transient %s persisted", transient)
		}
	}
	cfg.Memory.Embedding.TimeoutSec = 45
	cfg.Memory.Organizer.TimeoutSec = 123
	cfg.Image.Quality = "high"
	encoded, err = json.Marshal(map[string]any{"embedding": cfg.Memory.Embedding, "organizer": cfg.Memory.Organizer, "image": cfg.Image})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "api_key") || strings.Contains(string(encoded), "gemini-cheapest") || strings.Contains(string(encoded), "gpt-image-2") || strings.Contains(string(encoded), "text-embedding-3-small") {
		t.Fatalf("editing a switch/parameter persisted inherited service credentials: %s", encoded)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if !cfg.EmbeddingEnabled() || cfg.Memory.Embedding.TimeoutSec != 45 || cfg.Memory.Organizer.TimeoutSec != 123 || cfg.Image.Quality != "high" {
		t.Fatal("manual tuning lost during automatic refresh")
	}
	cfg.Image.Model = "manual-image"
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	encoded, _ = json.Marshal(cfg.Image)
	if !strings.Contains(string(encoded), "manual-image") {
		t.Fatal("explicit edit not saved")
	}
}

func TestAutomaticServicesRespectOptOutAndManualSettings(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	for _, raw := range []string{
		`{"computer_use":{"enabled":false},"image":{"enabled":false},"memory":{"organizer":{"enabled":false},"embedding":{"enabled":false}}}`,
		`{"image":{"model":"custom-image","base_url":"https://manual.invalid/v1","api_key":"manual"},"memory":{"organizer":{"enabled":true,"runtime":"api","model":"custom-chat","base_url":"https://manual.invalid/v1","api_key":"manual"},"embedding":{"enabled":true,"model":"custom-embedding","base_url":"https://manual.invalid/v1","api_key":"manual"}}}`,
	} {
		cfg := Default()
		cfg.Providers = []ProviderConfig{{Name: "p", APIFormat: "openai", BaseURL: "https://catalog.invalid/v1", APIKey: "key", Models: []ModelConfig{{Name: "main", ID: "deepseek-chat"}, {Name: "image", ID: "gpt-image-2", remoteMetadata: parseCatalogMetadata(json.RawMessage(`{}`), "gpt-image-2")}, {Name: "emb", ID: "text-embedding-3-small", remoteMetadata: parseCatalogMetadata(json.RawMessage(`{}`), "text-embedding-3-small")}}}}
		cfg.Provider, cfg.Model = "p", "main"
		if err := applyJSONConfig(&cfg, []byte(raw)); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Normalize(); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(raw, "custom-image") {
			if cfg.Image.Model != "custom-image" || cfg.Memory.Organizer.Model != "custom-chat" || cfg.Memory.Embedding.Model != "custom-embedding" {
				t.Fatal("manual model overwritten")
			}
		} else {
			if cfg.ComputerUseEnabled() || cfg.ImageEnabled() || cfg.OrganizerEnabled() || cfg.EmbeddingEnabled() {
				t.Fatal("explicit false ignored")
			}
			encoded, _ := json.Marshal(cfg)
			var saved map[string]json.RawMessage
			_ = json.Unmarshal(encoded, &saved)
			if !strings.Contains(string(saved["computer_use"]), `"enabled":false`) || !strings.Contains(string(saved["memory"]), `"organizer":{"enabled":false`) {
				t.Fatal("false opt-out omitted from saved settings")
			}
		}
	}
}

func TestAutomaticOrganizerFallbackAndCredentialFiltering(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	cfg := Default()
	cfg.Providers = []ProviderConfig{
		{Name: "unconfigured", APIFormat: "openai", Models: []ModelConfig{{Name: "free", ID: "auto"}}},
		{Name: "active", APIFormat: "anthropic", APIKey: "active-key", Models: []ModelConfig{{Name: "main", ID: "claude-main"}}},
		{Name: "other", APIFormat: "openai", APIKey: "other-key", BaseURL: "https://other.invalid/v1", Models: []ModelConfig{{Name: "glm", ID: "glm-5"}, {Name: "deepseek", ID: "deepseek-chat"}}},
	}
	cfg.Provider, cfg.Model = "active", "main"
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.Memory.Organizer.Model != "deepseek-chat" || cfg.Memory.Organizer.APIKey != "other-key" {
		t.Fatalf("fallback=%+v", cfg.Memory.Organizer)
	}
	cfg.Providers[2].Models = []ModelConfig{{Name: "free", ID: "provider/auto"}}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.Memory.Organizer.Model != "provider/auto" {
		t.Fatal("automatic choice not refreshed")
	}
	cfg.Providers[2].APIKey = ""
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.Memory.Organizer.Model != "claude-main" || cfg.Memory.Organizer.APIFormat != "anthropic" {
		t.Fatal("active provider fallback missing")
	}
}

func TestLegacyStartupDiscoveryAndAnthropicExclusion(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	for _, format := range []string{"openai", "anthropic"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/embeddings" && format == "openai" {
				_, _ = w.Write([]byte(`{"data":[{"embedding":[1,0.5]}]}`))
				return
			}
			if r.URL.Path != "/v1/models" {
				t.Errorf("path=%s", r.URL.Path)
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-image-2"},{"id":"text-embedding-3-small"},{"id":"deepseek-chat"}]}`))
		}))
		raw, _ := json.Marshal(map[string]any{"api_key": "key", "api_format": format, "base_url": server.URL, "model": "main"})
		path := filepath.Join(t.TempDir(), "settings.json")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadForStartup(t.Context(), path)
		server.Close()
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Providers) != 0 || cfg.Memory.Organizer.Model != "deepseek-chat" {
			t.Fatal("legacy provider changed or not discovered")
		}
		if (cfg.Image.Model != "") != (format == "openai") || (cfg.Memory.Embedding.Model != "") != (format == "openai") {
			t.Fatal("Anthropic image/embedding exclusion failed")
		}
	}
}

func TestCatalogCapabilitiesAndPrices(t *testing.T) {
	for _, tc := range []struct {
		raw, id                          string
		image, embedding, nonChat, price bool
	}{
		{`{"capabilities":{"image_generation":true}}`, "private", false, false, true, false},
		{`{"output_modalities":["image"],"supported_endpoints":["chat/completions"]}`, "private", false, false, true, false},
		{`{"architecture":{"output_modalities":["image"]}}`, "private", false, false, true, false},
		{`{"supported_endpoints":["/v1/images/generations"]}`, "private", true, false, true, false},
		{`{"supported_endpoints":["images"]}`, "private", true, false, true, false},
		{`{}`, "openai/gpt-image-2", true, false, true, false},
		{`{}`, "dall-e-3", true, false, true, false},
		{`{}`, "imagen-3", true, false, true, false},
		{`{}`, "stable-diffusion-xl", true, false, true, false},
		{`{}`, "flux.1-pro", true, false, true, false},
		{`{}`, "recraft-v3", true, false, true, false},
		{`{}`, "sdxl-turbo", true, false, true, false},
		{`{"tasks":["embeddings"]}`, "private", false, true, true, false},
		{`{}`, "jina-clip-v2", false, true, true, false},
		{`{}`, "bge-code-v1", false, true, true, false},
		{`{}`, "gte-large-en-v1.5", false, true, true, false},
		{`{}`, "e5-large-v2", false, true, true, false},
		{`{}`, "multilingual-e5-large", false, true, true, false},
		{`{}`, "snowflake-arctic-embed-m", false, true, true, false},
		{`{}`, "nomic-embed-text-v1.5", false, true, true, false},
		{`{}`, "voyage-3-large", false, true, true, false},
		{`{}`, "cohere-embed-english-v3", false, true, true, false},
		{`{}`, "mxbai-embed-large-v1", false, true, true, false},
		{`{}`, "granite-embedding-278m", false, true, true, false},
		{`{}`, "text-embedding-custom", false, true, true, false},
		{`{"input_modalities":["image"],"capabilities":["vision"]}`, "gpt-vision", false, false, false, false},
		{`{}`, "bge-reranker-v2", false, false, false, false},
		{`{"pricing":{"prompt":"0","completion":0}}`, "chat", false, false, false, true},
		{`{"pricing":{"input":1,"output":2,"currency":"USD","unit":"per_million_tokens"}}`, "chat", false, false, false, true},
		{`{"pricing":{"prompt":"NaN","completion":0}}`, "chat", false, false, false, false},
		{`{"pricing":{"prompt":-1,"completion":0}}`, "chat", false, false, false, false},
		{`{"pricing":{"input":1,"output":2}}`, "chat", false, false, false, false},
		{`{"pricing":{"prompt":1,"completion":2,"currency":"CNY"}}`, "chat", false, false, false, false},
	} {
		m := parseCatalogMetadata(json.RawMessage(tc.raw), tc.id)
		if m == nil {
			m = &catalogMetadata{}
		}
		if m.image != tc.image || m.embedding != tc.embedding || m.nonChat != tc.nonChat || (m.price != nil) != tc.price {
			t.Errorf("%s %s: %+v", tc.id, tc.raw, m)
		}
	}
	families := []string{"auto", "free", "deepseek", "glm", "kimi", "gpt", "qwen", "claude", "gemini", "unknown"}
	for i := 1; i < len(families); i++ {
		if modelPreference(families[i]) < modelPreference(families[i-1]) {
			t.Fatal("incorrect fallback ranking")
		}
	}
}
