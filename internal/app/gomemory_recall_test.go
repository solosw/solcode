package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/sqlite"
	"github.com/solosw/gomemory/write"
	"github.com/solosw/solcode/internal/config"
)

func TestMemoryRecallAuthorizedPreservesOwnVectorRecall(t *testing.T) {
	var queries, documents []string
	provider := &memoryEmbeddingProviderStub{
		query: func(_ context.Context, text string) ([]float32, error) {
			queries = append(queries, text)
			return []float32{1, 0}, nil
		},
		document: func(_ context.Context, text string) ([]float32, error) {
			documents = append(documents, text)
			if strings.HasPrefix(text, "FOREIGN") {
				return []float32{1, 0}, nil
			}
			return []float32{0.8, 0.6}, nil
		},
	}
	components, err := newMemoryEmbeddings(t.Context(), config.EmbeddingConfig{Type: "api", Model: "authorized-test"}, provider)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = components.Close() })
	db, err := sqlite.Open(t.Context(), sqlite.Config{Path: filepath.Join(t.TempDir(), "memory.db"), Space: components.space()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	runtime := &memoryRuntime{store: db, embeddings: components}
	scope := runtime.scope(t.TempDir(), "current", semanticLayer)
	partition := gomemory.Partition{Scope: scope, Layer: semanticLayer}
	own := seedResolverFact(t, runtime, partition, "own", "automobiles require servicing", "current")
	indexer, err := components.newIndexer(db)
	if err != nil {
		t.Fatal(err)
	}
	index := func(records []gomemory.Memory) {
		t.Helper()
		receipt, err := indexer.Index(t.Context(), write.IndexRequest{OperationID: fmt.Sprintf("index:%s:%d", records[0].Ref.ID, records[0].Version), Partition: partition, Memories: records})
		if err != nil || receipt.State != write.IndexSearchable {
			t.Fatalf("index=%#v err=%v", receipt, err)
		}
	}
	records := []gomemory.Memory{own}
	for i := 0; i < 30; i++ {
		records = append(records, seedResolverFact(t, runtime, partition, fmt.Sprintf("foreign-%02d", i), fmt.Sprintf("FOREIGN private payload %d", i), "other"))
	}
	index(records)
	// A shared top-1 query finds only a foreign record. Authorization must be
	// applied before top-K so this cannot hide the lower-ranked local synonym.
	for _, updated := range []bool{false, true} {
		if updated {
			draft := gomemory.Draft{Kind: gomemory.KindFact, Content: "automobiles require periodic servicing", Sources: own.Sources}
			result, err := db.Commit(t.Context(), gomemory.ChangeSet{OperationID: "update-own", Partition: partition, Changes: []gomemory.Change{{Ref: own.Ref, Kind: gomemory.ChangeReplace, ExpectedVersion: own.Version, Draft: &draft}}})
			if err != nil {
				t.Fatal(err)
			}
			own = result.Outcomes[0].Memory.Clone()
			stale, err := runtime.recallAuthorized(t.Context(), semanticLayer, scope, "vehicle maintenance", 1, "current", false)
			if err != nil || len(stale) != 0 {
				t.Fatalf("stale vector version returned updated content: %#v err=%v", stale, err)
			}
			index([]gomemory.Memory{own})
		}
		queries = nil
		documents = nil
		got, err := runtime.recallAuthorized(t.Context(), semanticLayer, scope, "vehicle maintenance", 1, "current", false)
		if err != nil || len(got) != 1 || got[0].Ref != own.Ref || got[0].Version != own.Version {
			t.Fatalf("updated=%v recall=%#v err=%v", updated, got, err)
		}
		if strings.Contains(got[0].Content, "FOREIGN") {
			t.Fatal("foreign record leaked")
		}
		if len(queries) != 1 || queries[0] != "vehicle maintenance" || len(documents) != 0 {
			t.Fatalf("recall sent corpus to provider: query=%v documents=%v", queries, documents)
		}
		queries = nil
		recent, err := runtime.recallAuthorized(t.Context(), semanticLayer, scope, "", 1, "current", false)
		if err != nil || len(recent) != 1 || recent[0].Ref != own.Ref || len(queries) != 0 {
			t.Fatalf("recent=%#v queries=%v err=%v", recent, queries, err)
		}
	}
}

func TestMemoryRecallAuthorizedKeepsUpdatedLexicalRecords(t *testing.T) {
	runtime, scope := newResolverRuntime(t)
	partition := gomemory.Partition{Scope: scope, Layer: semanticLayer}
	own := seedResolverFact(t, runtime, partition, "own", "repository uses Rust", "current")
	draft := gomemory.Draft{Kind: gomemory.KindFact, Content: "repository uses Go", Sources: own.Sources}
	_, err := runtime.store.Commit(t.Context(), gomemory.ChangeSet{OperationID: "update", Partition: partition, Changes: []gomemory.Change{{Ref: own.Ref, Kind: gomemory.ChangeReplace, ExpectedVersion: own.Version, Draft: &draft}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := runtime.recallAuthorized(t.Context(), semanticLayer, scope, "Go", 1, "current", false)
	if err != nil || len(got) != 1 || got[0].Version != 2 || got[0].Content != draft.Content {
		t.Fatalf("updated lexical recall=%#v err=%v", got, err)
	}
}
