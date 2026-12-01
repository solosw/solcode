package local

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/ollama"
	"github.com/solosw/gomemory/embedding"
)

func discoveryServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	revision := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			if r.Method != "GET" {
				t.Errorf("unexpected tags method %s", r.Method)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]any{"name": DefaultChatModel, "digest": "chat-revision"}, map[string]any{"name": DefaultEmbeddingModel + ":latest", "digest": revision.Load()}}})
		case "/api/embed":
			var request struct {
				Input    []string
				Truncate bool
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if request.Truncate {
				t.Error("discovery silently truncates embeddings")
			}
			vectors := make([][]float32, len(request.Input))
			for i := range vectors {
				vectors[i] = []float32{1, 0}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": vectors})
		case "/api/chat":
			content, _ := json.Marshal(map[string]any{"content": "A persisted summary", "source_indices": []int{0}})
			_ = json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]any{"role": "assistant", "content": string(content)}, "eval_count": 20})
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	return server, revision
}

// tags normally returns a string digest. Keep its mutable value as a string in
// the response via a wrapper to exercise real discovery decoding.
func validDiscoveryServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	revision := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			digest := "embedding-v1"
			if revision.Load() != 0 {
				digest = "embedding-v2"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]any{"name": DefaultChatModel, "digest": "chat-revision"}, map[string]any{"name": DefaultEmbeddingModel + ":latest", "digest": digest}}})
		case "/api/embed":
			var request struct {
				Input    []string
				Truncate *bool
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if request.Truncate == nil || *request.Truncate {
				t.Error("embedding must explicitly disable truncation")
			}
			vectors := make([][]float32, len(request.Input))
			for i := range vectors {
				vectors[i] = []float32{1, 0}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": vectors})
		case "/api/chat":
			content, _ := json.Marshal(map[string]any{"content": "A persisted summary", "source_indices": []int{0}})
			_ = json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]any{"role": "assistant", "content": string(content)}, "eval_count": 20})
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	return server, revision
}

func TestDefaultModelSpaceIncludesRevisionAndPreprocessing(t *testing.T) {
	server, revision := validDiscoveryServer(t)
	config := ollama.Config{BaseURL: server.URL, HTTPClient: server.Client()}
	space := func() embedding.Space {
		models, err := defaultModels(context.Background(), config)
		if err != nil {
			t.Fatal(err)
		}
		result, err := models.Space(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if result.Dimensions != 2 || result.Metric != embedding.MetricCosine {
			t.Fatalf("invalid discovered space: %+v", result)
		}
		return result
	}
	original := space()
	if space() != original {
		t.Fatal("space identity not stable")
	}
	revision.Store(1)
	if space() == original {
		t.Fatal("digest change reused old space")
	}
	revision.Store(0)
	config.QueryPrefix = "search: "
	if space() == original {
		t.Fatal("prefix change reused old space")
	}
}

func TestDefaultOllamaSummaryPersistsAndReopens(t *testing.T) {
	server, revision := validDiscoveryServer(t)
	config := Config{Path: filepath.Join(t.TempDir(), "memory.db"), Ollama: ollama.Config{BaseURL: server.URL, HTTPClient: server.Client()}}
	client, err := Open(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	scope := memory.Scope{Tenant: "test", Namespace: "persistent", OwnerType: "user", OwnerID: "alice"}
	saved, err := client.Remember(context.Background(), memory.RememberRequest{Scope: scope, Content: "I prefer Go"})
	if err != nil {
		t.Fatal(err)
	}
	record := saved.Memories[0]
	summary, err := client.Summarize(context.Background(), SummaryRequest{Scope: scope, Sources: []memory.VersionedRef{{Ref: record.Ref, Version: record.Version}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.Memories) != 1 || summary.Memories[0].Kind != memory.KindSummary {
		t.Fatalf("summary not saved: %+v", summary)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	client, err = Open(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	recalled, err := client.Recall(context.Background(), memory.Query{Scope: scope, Text: "preferences", Limit: 10})
	if err != nil || len(recalled.Candidates) != 2 {
		t.Fatalf("reopen lost record or vector: %+v, %v", recalled, err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	revision.Store(1)
	if replacement, err := Open(context.Background(), config); !errors.Is(err, memory.ErrInvalid) {
		if replacement != nil {
			_ = replacement.Close()
		}
		t.Fatalf("model revision change accepted old database: %v", err)
	}
	revision.Store(0)
	client, err = Open(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	records, err := client.List(context.Background(), scope)
	if err != nil || len(records) != 2 {
		t.Fatalf("failed open changed stored data: %+v, %v", records, err)
	}
}

func TestDefaultModelDiscoveryDoesNotPullMissingModels(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/api/tags" {
			t.Errorf("unexpected model request: %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"models":[]}`))
	}))
	defer server.Close()
	_, err := defaultModels(context.Background(), ollama.Config{BaseURL: server.URL})
	if !errors.Is(err, memory.ErrCapability) || requests.Load() != 1 {
		t.Fatalf("missing models: %v calls=%d", err, requests.Load())
	}
}

func TestExplicitSpaceAvoidsModelDiscovery(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); w.WriteHeader(500) }))
	defer server.Close()
	config := ollama.Config{BaseURL: server.URL, Space: embedding.Space{ID: "host-pinned", Dimensions: 2, Metric: embedding.MetricCosine}}
	if _, err := defaultModels(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 0 {
		t.Fatal("explicit model configuration probed service")
	}
}

func TestDiscoveryRejectsMalformedResponsesAndCancellation(t *testing.T) {
	for name, body := range map[string]string{"null": "null", "service": `{"error":"failed"}`, "trailing": `{"models":[]} {}`} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
			defer server.Close()
			if _, err := defaultModels(context.Background(), ollama.Config{BaseURL: server.URL}); err == nil {
				t.Fatal("malformed discovery accepted")
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := defaultModels(ctx, ollama.Config{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
	// Numeric digest is not a valid model revision string.
	server, _ := discoveryServer(t)
	if _, err := defaultModels(context.Background(), ollama.Config{BaseURL: server.URL}); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("invalid model digest accepted: %v", err)
	}
}
