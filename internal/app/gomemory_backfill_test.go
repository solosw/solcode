package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/sqlite"
	"github.com/solosw/solcode/internal/config"
)

func TestMemoryVectorBackfillResumesAfterEmbeddingFailure(t *testing.T) {
	documents := 0
	provider := &memoryEmbeddingProviderStub{
		query: func(_ context.Context, _ string) ([]float32, error) { return []float32{1, 0}, nil },
		document: func(_ context.Context, _ string) ([]float32, error) {
			documents++
			if documents == 1 {
				return nil, errors.New("temporary embedding failure")
			}
			return []float32{1, 0}, nil
		},
	}
	components, err := newMemoryEmbeddings(t.Context(), config.EmbeddingConfig{Model: "backfill-test"}, provider)
	if err != nil {
		t.Fatal(err)
	}
	defer components.Close()
	db, err := sqlite.Open(t.Context(), sqlite.Config{Path: filepath.Join(t.TempDir(), "memory.db"), Space: components.space()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	partition := gomemory.Partition{Scope: gomemory.Scope{Tenant: "test", Namespace: "project", OwnerType: "project", OwnerID: "one"}, Layer: semanticLayer}
	record := gomemory.Memory{Ref: gomemory.MemoryRef{Partition: partition, ID: "fact"}, Version: 1, Status: gomemory.StatusActive, Kind: gomemory.KindFact, Content: "historical fact"}
	if _, err := db.Create(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	indexer, err := components.newIndexer(db)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &memoryRuntime{store: db, embeddings: components, indexer: indexer}
	if err := runtime.backfillVectors(t.Context()); err == nil {
		t.Fatal("first pass should fail")
	}
	missing, err := db.ListMissingVectors(t.Context(), components.space(), 10)
	if err != nil || len(missing) != 1 {
		t.Fatalf("failed record was not left pending: %+v %v", missing, err)
	}
	if err := runtime.backfillVectors(t.Context()); err != nil {
		t.Fatal(err)
	}
	missing, err = db.ListMissingVectors(t.Context(), components.space(), 10)
	if err != nil || len(missing) != 0 || documents != 2 {
		t.Fatalf("retry did not finish: pending=%+v documents=%d err=%v", missing, documents, err)
	}
}
