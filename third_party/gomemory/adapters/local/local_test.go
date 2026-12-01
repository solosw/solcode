package local_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/local"
	"github.com/solosw/gomemory/adapters/ollama"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/write"
)

func modelServer(t *testing.T, failEmbed bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	calls := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/embed":
			if failEmbed {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			var req struct{ Input []string }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			vectors := make([][]float32, len(req.Input))
			for i, text := range req.Input {
				vectors[i] = []float32{0, 1}
				if strings.Contains(text, "Go") {
					vectors[i] = []float32{1, 0}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": vectors})
		case "/api/chat":
			content, _ := json.Marshal(map[string]any{"drafts": []any{map[string]any{"kind": "fact", "content": "I prefer Go", "source_indices": []int{0}}}})
			_ = json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]string{"role": "assistant", "content": string(content)}})
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	return server, calls
}

func config(server *httptest.Server, facts bool) local.Config {
	return local.Config{Models: ollama.Config{BaseURL: server.URL, ChatModel: "chat:revision", EmbeddingModel: "embed:revision", Space: embedding.Space{ID: "test-space", Dimensions: 2, Metric: embedding.MetricCosine}, HTTPClient: server.Client()}, ExtractFacts: facts}
}

func owner(id string) memory.Scope {
	return memory.Scope{Tenant: "benchmark", Namespace: "local", OwnerType: "user", OwnerID: id}
}

func TestRawSemanticRoundTripAndScopeIsolation(t *testing.T) {
	server, calls := modelServer(t, false)
	runtime, err := local.New(config(server, false))
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("construction performed network I/O")
	}
	ctx := context.Background()
	for _, item := range []struct{ who, text string }{{"alice", "I prefer Rust"}, {"alice", "I prefer Go"}, {"bob", "Foreign Go secret"}} {
		if _, err := runtime.Engine.Remember(ctx, memory.RememberRequest{Scope: owner(item.who), Content: item.text, Sources: []memory.SourceRef{{ID: item.who + item.text}}}); err != nil {
			t.Fatal(err)
		}
	}
	result, err := runtime.Engine.Recall(ctx, memory.Query{Scope: owner("alice"), Text: "Go", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != 1 || result.Candidates[0].Memory.Content != "I prefer Go" || result.Candidates[0].Memory.Ref.Partition.Scope != owner("alice") {
		t.Fatalf("unexpected retrieval: %+v", result)
	}
}

func TestRawAndFactsInheritExpiry(t *testing.T) {
	for _, facts := range []bool{false, true} {
		name := "raw"
		if facts {
			name = "facts"
		}
		t.Run(name, func(t *testing.T) {
			server, _ := modelServer(t, false)
			runtime, err := local.New(config(server, facts))
			if err != nil {
				t.Fatal(err)
			}
			expiry := time.Now().Add(-time.Hour)
			expected := expiry
			saved, err := runtime.Engine.Remember(context.Background(), memory.RememberRequest{Scope: owner("alice"), Content: "I prefer Go", ExpiresAt: &expiry, Sources: []memory.SourceRef{{ID: "turn-1"}}})
			if err != nil {
				t.Fatal(err)
			}
			if len(saved.Memories) != 1 || saved.Memories[0].ExpiresAt == nil || !saved.Memories[0].ExpiresAt.Equal(expected) {
				t.Fatalf("expiry lost: %+v", saved)
			}
			expiry = time.Now().Add(time.Hour)
			record, err := runtime.Records.Get(context.Background(), saved.Memories[0].Ref)
			if err != nil || !record.ExpiresAt.Equal(expected) {
				t.Fatalf("expiry aliased: %+v, %v", record, err)
			}
			result, err := runtime.Engine.Recall(context.Background(), memory.Query{Scope: owner("alice"), Text: "Go", Limit: 10})
			if err != nil || len(result.Candidates) != 0 {
				t.Fatalf("expired memory visible: %+v, %v", result, err)
			}
		})
	}
}

func TestIndexFailurePreservesCommittedRecord(t *testing.T) {
	server, _ := modelServer(t, true)
	runtime, err := local.New(config(server, false))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := runtime.Engine.Remember(context.Background(), memory.RememberRequest{Scope: owner("alice"), Content: "Go"})
	var processing *write.ProcessingError
	if !errors.As(err, &processing) || len(saved.Memories) != 1 {
		t.Fatalf("expected partial commit and processing error: %+v, %v", saved, err)
	}
	record, getErr := runtime.Records.Get(context.Background(), saved.Memories[0].Ref)
	if getErr != nil || record.Content != "Go" {
		t.Fatalf("commit lost: %+v, %v", record, getErr)
	}
}
