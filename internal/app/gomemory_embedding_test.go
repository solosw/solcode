package app

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/sqlite"
	gmembedding "github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/write"
	"github.com/solosw/solcode/internal/config"
)

type memoryEmbeddingProviderStub struct {
	query    func(context.Context, string) ([]float32, error)
	document func(context.Context, string) ([]float32, error)
	closed   bool
}

func (p *memoryEmbeddingProviderStub) Embed(ctx context.Context, text string) ([]float32, error) {
	return p.query(ctx, text)
}
func (p *memoryEmbeddingProviderStub) EmbedDocument(ctx context.Context, text string) ([]float32, error) {
	return p.document(ctx, text)
}
func (p *memoryEmbeddingProviderStub) Close() error { p.closed = true; return nil }

func TestMemoryInitializationBoundsEmbeddingProbe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	cfg := config.Default()
	cfg.WorkDir = t.TempDir()
	cfg.Memory.Path = filepath.Join(t.TempDir(), "memory.db")
	cfg.Memory.Embedding = config.EmbeddingConfig{Enabled: true, Type: "api", Model: "probe", APIKey: "test", BaseURL: server.URL, TimeoutSec: 300}
	started := time.Now()
	runtime, err := openMemoryRuntime(t.Context(), cfg)
	if runtime != nil {
		defer runtime.close()
		t.Fatal("stalled probe unexpectedly initialized memory")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected initialization timeout, got %v", err)
	}
	if elapsed := time.Since(started); elapsed > memoryInitializationTimeout+3*time.Second {
		t.Fatalf("initialization exceeded its deadline: %v", elapsed)
	}
}

func TestMemoryEmbeddingsDisabledNeedsNoProvider(t *testing.T) {
	components, err := openMemoryEmbeddings(t.Context(), config.EmbeddingConfig{Type: "gguf", Model: "missing.gguf"})
	if err != nil || components != nil {
		t.Fatalf("disabled embeddings = %#v, %v", components, err)
	}
	if components.space() != (gmembedding.Space{}) {
		t.Fatal("text-only runtime must not claim an embedding space")
	}
	if indexer, err := components.newIndexer(nil); err != nil || indexer != nil {
		t.Fatalf("disabled indexer = %v, %v", indexer, err)
	}
	if err := components.Close(); err != nil {
		t.Fatal(err)
	}
	repository, err := sqlite.Open(t.Context(), sqlite.Config{Path: filepath.Join(t.TempDir(), "text-only.db"), Space: components.space()})
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	lexical, err := retrieve.NewRepository(repository)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := components.newRetriever(repository, lexical)
	if err != nil || actual != lexical {
		t.Fatalf("disabled embeddings changed lexical retriever: %v", err)
	}
}

type memoryQueryOnlyProviderStub struct {
	embed func(context.Context, string) ([]float32, error)
}

func (p *memoryQueryOnlyProviderStub) Embed(ctx context.Context, text string) ([]float32, error) {
	return p.embed(ctx, text)
}
func (p *memoryQueryOnlyProviderStub) Close() error { return nil }

func TestMemoryProviderEmbedderSupportsQueryOnlyProvider(t *testing.T) {
	calls := 0
	provider := &memoryQueryOnlyProviderStub{embed: func(context.Context, string) ([]float32, error) {
		calls++
		return []float32{1, 0}, nil
	}}
	space := gmembedding.Space{ID: "query-only", Dimensions: 2, Metric: gmembedding.MetricCosine}
	adapter := &memoryProviderEmbedder{provider: provider, space: space}
	_, err := adapter.Embed(t.Context(), gmembedding.Request{Space: space, Purpose: gmembedding.PurposeDocument, Texts: []string{"document"}})
	if err != nil || calls != 1 {
		t.Fatalf("document fallback to provider Embed: calls=%d err=%v", calls, err)
	}
}

func TestMemoryProviderEmbedderPreservesPurposeAndBatchOrder(t *testing.T) {
	var queries, documents []string
	provider := &memoryEmbeddingProviderStub{
		query: func(_ context.Context, text string) ([]float32, error) {
			queries = append(queries, text)
			return []float32{1, 0}, nil
		},
		document: func(_ context.Context, text string) ([]float32, error) {
			documents = append(documents, text)
			return []float32{0, 1}, nil
		},
	}
	components, err := newMemoryEmbeddings(t.Context(), config.EmbeddingConfig{Model: "test-model"}, provider)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = components.Close() })
	for _, purpose := range []gmembedding.Purpose{gmembedding.PurposeQuery, gmembedding.PurposeDocument} {
		request := gmembedding.Request{Space: components.space(), Purpose: purpose, Texts: []string{"first", "second"}}
		result, err := components.embedder.Embed(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		if err := result.ValidateFor(request); err != nil {
			t.Fatal(err)
		}
		if purpose == gmembedding.PurposeDocument && result.Vectors[0][1] != 1 {
			t.Fatal("document encoding used query prefix")
		}
	}
	if len(queries) != 3 || queries[1] != "first" || queries[2] != "second" || strings.Join(documents, ",") != "first,second" {
		t.Fatalf("queries=%v documents=%v", queries, documents)
	}
	badSpace := components.space()
	badSpace.ID += "-different-model"
	_, err = components.embedder.Embed(t.Context(), gmembedding.Request{Space: badSpace, Purpose: gmembedding.PurposeQuery, Texts: []string{"reject"}})
	if !errors.Is(err, gomemory.ErrInvalid) || len(queries) != 3 {
		t.Fatalf("incompatible space reached provider: err=%v queries=%v", err, queries)
	}
}

func TestMemoryProviderEmbedderRejectsInvalidAndPartialBatches(t *testing.T) {
	space := gmembedding.Space{ID: "test", Dimensions: 2, Metric: gmembedding.MetricCosine}
	for _, tc := range []struct {
		name   string
		vector []float32
	}{
		{"dimensions", []float32{1}},
		{"non-finite", []float32{float32(math.NaN()), 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &memoryEmbeddingProviderStub{query: func(context.Context, string) ([]float32, error) { return tc.vector, nil }}
			adapter := &memoryProviderEmbedder{provider: provider, space: space}
			result, err := adapter.Embed(t.Context(), gmembedding.Request{Space: space, Purpose: gmembedding.PurposeQuery, Texts: []string{"query"}})
			if !errors.Is(err, gomemory.ErrInvalid) || len(result.Vectors) != 0 {
				t.Fatalf("invalid vector accepted: %#v %v", result, err)
			}
		})
	}
	calls := 0
	provider := &memoryEmbeddingProviderStub{query: func(context.Context, string) ([]float32, error) {
		calls++
		if calls == 2 {
			return nil, context.DeadlineExceeded
		}
		return []float32{1, 0}, nil
	}}
	adapter := &memoryProviderEmbedder{provider: provider, space: space}
	result, err := adapter.Embed(t.Context(), gmembedding.Request{Space: space, Purpose: gmembedding.PurposeQuery, Texts: []string{"first", "second"}})
	if !errors.Is(err, context.DeadlineExceeded) || len(result.Vectors) != 0 {
		t.Fatalf("partial batch returned as success: %#v %v", result, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = adapter.Embed(ctx, gmembedding.Request{Space: space, Purpose: gmembedding.PurposeQuery, Texts: []string{"third"}})
	if !errors.Is(err, context.Canceled) || calls != 2 {
		t.Fatalf("canceled request reached provider: calls=%d err=%v", calls, err)
	}
}

func TestMemoryEmbeddingIdentityPinsModelConfigurationWithoutCredentials(t *testing.T) {
	cfg := config.EmbeddingConfig{Type: "api", Model: "embedding-v1", BaseURL: "https://example.test/v1", APIKey: "secret-one", Dimensions: 2}
	base, err := memoryEmbeddingIdentity(t.Context(), cfg, 2)
	if err != nil {
		t.Fatal(err)
	}
	credentialChange := cfg
	credentialChange.APIKey = "secret-two"
	credentialChange.BaseURL = "https://user:password@example.test/v1?api_key=secret#private"
	same, err := memoryEmbeddingIdentity(t.Context(), credentialChange, 2)
	if err != nil || base != same {
		t.Fatalf("credentials changed space: %v %v err=%v", base, same, err)
	}
	for _, change := range []func(*config.EmbeddingConfig){
		func(c *config.EmbeddingConfig) { c.Model = "embedding-v2" },
		func(c *config.EmbeddingConfig) { c.BaseURL = "https://other.test/v1" },
		func(c *config.EmbeddingConfig) { c.Dimensions = 3 },
	} {
		changed := cfg
		change(&changed)
		space, err := memoryEmbeddingIdentity(t.Context(), changed, 2)
		if err != nil || space.ID == base.ID {
			t.Fatalf("model configuration did not change space: %v %v", space, err)
		}
	}
	path := filepath.Join(t.TempDir(), "test.gguf")
	if err := os.WriteFile(path, []byte("first weights"), 0600); err != nil {
		t.Fatal(err)
	}
	local := config.EmbeddingConfig{Type: "gguf", Model: "test.gguf", ModelPath: path}
	first, err := memoryEmbeddingIdentity(t.Context(), local, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("other weights"), 0600); err != nil {
		t.Fatal(err)
	}
	second, err := memoryEmbeddingIdentity(t.Context(), local, 2)
	if err != nil || first.ID == second.ID {
		t.Fatalf("replaced GGUF weights reused space: %v", err)
	}
}

func TestMemoryEmbeddingsIndexAndHybridRecallUseSQLite(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		var payload struct {
			Model      string
			Dimensions int
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if payload.Model != "test-model" || payload.Dimensions != 2 {
			t.Errorf("payload = %#v", payload)
		}
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1,0]}]}`))
	}))
	defer server.Close()
	components, err := openMemoryEmbeddings(t.Context(), config.EmbeddingConfig{Enabled: true, Type: "api", BaseURL: server.URL, APIKey: "test-key", Model: "test-model", Dimensions: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer components.Close()
	path := filepath.Join(t.TempDir(), "memory.db")
	db, err := sqlite.Open(t.Context(), sqlite.Config{Path: path, Space: components.space()})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := write.NewRaw(db)
	if err != nil {
		t.Fatal(err)
	}
	scope := gomemory.Scope{Tenant: "test", Namespace: "project", OwnerType: "project", OwnerID: "one"}
	partition := gomemory.Partition{Scope: scope, Layer: "semantic"}
	written, err := raw.Write(t.Context(), gomemory.WriteRequest{RememberRequest: gomemory.RememberRequest{Scope: scope, Content: "automobile", Kind: gomemory.KindFact}, Layer: partition.Layer})
	if err != nil {
		t.Fatal(err)
	}
	indexer, err := components.newIndexer(db)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := indexer.Index(t.Context(), write.IndexRequest{OperationID: "index-auto", Partition: partition, Memories: written.Memories})
	if err != nil || receipt.State != write.IndexSearchable {
		t.Fatalf("index receipt=%#v err=%v", receipt, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = sqlite.Open(t.Context(), sqlite.Config{Path: path, Space: components.space()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	lexical, err := retrieve.NewBM25(retrieve.BM25Config{Repository: db})
	if err != nil {
		t.Fatal(err)
	}
	hybrid, err := components.newRetriever(db, lexical)
	if err != nil {
		t.Fatal(err)
	}
	query := gomemory.RetrieveRequest{Query: gomemory.Query{Scope: scope, Text: "transport", Limit: 5}, Layer: partition.Layer}
	found, err := hybrid.Retrieve(t.Context(), query)
	if err != nil || len(found) != 1 || found[0].Memory.Content != "automobile" {
		t.Fatalf("vector-only synonym recall: %#v err=%v", found, err)
	}
	query.Scope.OwnerID = "other-project"
	found, err = hybrid.Retrieve(t.Context(), query)
	if err != nil || len(found) != 0 {
		t.Fatalf("scope leaked: %#v err=%v", found, err)
	}
	if requests != 4 {
		t.Fatalf("requests=%d, want probe + document + two queries", requests)
	}
	incompatible := components.space()
	incompatible.ID += "changed-model"
	other, err := sqlite.Open(t.Context(), sqlite.Config{Path: path, Space: incompatible, AllowSpaceChanges: true})
	if err != nil {
		t.Fatalf("open database with replacement model space: %v", err)
	}
	defer other.Close()
	missing, err := other.ListMissingVectors(t.Context(), incompatible, 10)
	if err != nil || len(missing) != 1 || missing[0].Content != "automobile" {
		t.Fatalf("replacement model did not request historical backfill: %+v %v", missing, err)
	}
}
