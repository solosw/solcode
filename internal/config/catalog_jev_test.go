package config

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/solosw/solcode/internal/systemone"
)

func TestCatalogJevStartupClassifiesAndProbes(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("TYPESAFE_BASE_URL", "")
	var catalogs, evaluations, probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key" {
			t.Error("missing configured credentials")
		}
		switch r.URL.Path {
		case "/v1/models":
			catalogs.Add(1)
			fmt.Fprint(w, `{"data":[{"id":"jev-1"},{"id":"main-chat","architecture":{"output_modalities":["text"]},"pricing":{"prompt":"0","completion":"0"}},{"id":"private-vector","description":"produces numeric vectors"},{"id":"private-picture","description":"produces pixel images"},{"id":"unknown-service"},{"id":"low-service"},{"id":"bad-service"},{"id":"vision-only","architecture":{"input_modalities":["image","text"],"output_modalities":["text"]}},{"id":"image-chat","architecture":{"output_modalities":["image"]}}]}`)
		case "/v1/systemone":
			evaluations.Add(1)
			var request struct {
				Model string `json:"model"`
				State struct {
					Models map[string]struct {
						ID          string `json:"id"`
						Description string `json:"description"`
					}
				} `json:"state"`
				Questions map[string]systemone.Question `json:"questions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			if request.Model != "jev-1" || len(request.Questions) != 5 {
				t.Errorf("unexpected batch: model=%s questions=%d", request.Model, len(request.Questions))
			}
			answers := map[string]any{}
			for key, model := range request.State.Models {
				choice, confidence := "unknown", 0.95
				switch model.ID {
				case "private-vector":
					choice = "embedding"
					if model.Description == "" {
						t.Error("catalog description missing")
					}
				case "private-picture":
					choice = "image_generation"
				case "low-service":
					choice = "embedding"
					confidence = 0.4
				case "bad-service":
					choice = "unexpected-choice"
				case "unknown-service":
				default:
					t.Errorf("explicit model was reclassified: %s", model.ID)
				}
				answers[key] = map[string]any{"type": "choice", "choice": choice, "confidence": confidence}
			}
			json.NewEncoder(w).Encode(map[string]any{"model": "jev-1", "answers": answers})
		case "/v1/embeddings":
			probes.Add(1)
			var request struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if request.Model != "private-vector" {
				t.Errorf("wrong probe model: %s", request.Model)
			}
			fmt.Fprint(w, `{"data":[{"embedding":[0.2,0.7]}]}`)
		default:
			t.Errorf("unexpected endpoint: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	path := writeDiscoveryConfig(t, []ProviderConfig{{Name: "p", APIFormat: "openai", APIKey: "key", BaseURL: server.URL, Models: []ModelConfig{{Name: "main", ID: "main-chat"}}}}, "main")
	cfg, err := LoadForStartup(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if catalogs.Load() != 1 || evaluations.Load() != 1 || probes.Load() != 1 {
		t.Fatalf("requests: models=%d evaluate=%d embeddings=%d", catalogs.Load(), evaluations.Load(), probes.Load())
	}
	if !cfg.JevEnabled() || cfg.Jev.Model != "jev-1" || cfg.Jev.BaseURL != server.URL+"/v1" || cfg.Jev.Routing || cfg.Jev.Guardrail {
		t.Fatalf("automatic Jev configuration: %+v", cfg.Jev)
	}
	if !cfg.EmbeddingEnabled() || cfg.Memory.Embedding.Model != "private-vector" {
		t.Fatalf("embedding not verified: %+v", cfg.Memory.Embedding)
	}
	if cfg.ImageEnabled() {
		t.Fatal("image output was treated as Images API compatibility")
	}
	if cfg.Memory.Organizer.Model != "main-chat" {
		t.Fatalf("organizer used non-chat model: %s", cfg.Memory.Organizer.Model)
	}
	for i := 0; i < 2; i++ {
		if err := cfg.Normalize(); err != nil {
			t.Fatal(err)
		}
		if !cfg.JevEnabled() || cfg.Jev.Model != "jev-1" {
			t.Fatal("Normalize lost automatic Jev")
		}
	}
	data, err := json.Marshal(cfg.Jev)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "jev-1") || strings.Contains(string(data), "key") || strings.Contains(string(data), `"enabled":true`) {
		t.Fatalf("automatic Jev persisted: %s", data)
	}
	cfg.Jev.Enabled = false
	data, err = json.Marshal(cfg.Jev)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"enabled":false`) {
		t.Fatalf("explicit off was lost: %s", data)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.JevEnabled() {
		t.Fatal("manual disable ignored")
	}
}

func TestAutomaticJevHonorsManualConfiguration(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("TYPESAFE_BASE_URL", "")
	for _, raw := range []string{`{"enabled":false}`, `{"enabled":true,"type":"local","model":"custom.gguf"}`, `{"enabled":true,"model":"chosen","base_url":"https://example.test","api_key":"manual"}`} {
		t.Run(raw, func(t *testing.T) {
			cfg := Default()
			if err := json.Unmarshal([]byte(raw), &cfg.Jev); err != nil {
				t.Fatal(err)
			}
			cfg.Providers = []ProviderConfig{{Name: "p", APIFormat: "openai", APIKey: "key", BaseURL: "https://catalog.test", Models: []ModelConfig{{Name: "main", ID: "main-chat"}, {Name: "jev", ID: "jev-1", remoteMetadata: &catalogMetadata{jev: true, nonChat: true}}}}}
			cfg.Model = "main"
			before := cfg.Jev.Model
			if err := cfg.Normalize(); err != nil {
				t.Fatal(err)
			}
			if cfg.Jev.Model != before {
				t.Fatal("catalog replaced manual Jev model")
			}
			data, err := json.Marshal(cfg.Jev)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(raw, `"enabled":false`) && !strings.Contains(string(data), `"enabled":false`) {
				t.Fatal("explicit disable did not persist")
			}
		})
	}
}

func TestCatalogJevFailureAndCancellationFallBack(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("TYPESAFE_BASE_URL", "")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(503) }))
	defer server.Close()
	cfg := Default()
	cfg.Jev = JevConfig{Enabled: true, APIKey: "key", BaseURL: server.URL}
	cfg.Providers = []ProviderConfig{{Name: "p", APIFormat: "openai", APIKey: "key", BaseURL: server.URL, Models: []ModelConfig{{Name: "main", ID: "unclassified"}}}}
	cfg.Model = "main"
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	cfg.classifyCatalogModels(t.Context())
	if calls.Load() != 1 || cfg.Providers[0].Models[0].remoteMetadata != nil {
		t.Fatal("failed classifier changed catalog")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg.classifyCatalogModels(ctx)
	if calls.Load() != 1 {
		t.Fatal("cancelled classification made a request")
	}
}

func TestCatalogJevExplicitOffSkipsStartupEvaluation(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("TYPESAFE_BASE_URL", "")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/models" {
			t.Error("disabled Jev made a request")
		}
		fmt.Fprint(w, `{"data":[{"id":"jev-latest"},{"id":"main-chat"}]}`)
	}))
	defer server.Close()
	path := writeDiscoveryConfig(t, []ProviderConfig{{Name: "p", APIFormat: "openai", APIKey: "key", BaseURL: server.URL, Models: []ModelConfig{{Name: "main", ID: "main-chat"}}}}, "main")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err = json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	settings["jev"] = map[string]any{"enabled": false}
	data, err = json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadForStartup(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JevEnabled() || calls.Load() != 1 {
		t.Fatal("explicit disabled Jev was activated")
	}
}
