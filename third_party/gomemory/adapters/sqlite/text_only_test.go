package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/retrieve"
	storeapi "github.com/solosw/gomemory/store"
)

func TestSQLiteCanEnableAndChangeVectorSpaceWithResumableBackfill(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "switch-space.db")
	textDB, err := Open(ctx, Config{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	partition := testPartition("alice", "facts")
	first := record("first", partition)
	if _, err := textDB.Create(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := textDB.Close(); err != nil {
		t.Fatal(err)
	}

	space1 := testSpace()
	db, err := Open(ctx, Config{Path: path, Space: space1, AllowSpaceChanges: true})
	if err != nil {
		t.Fatalf("enable vector space on text database: %v", err)
	}
	missing, err := db.ListMissingVectors(ctx, space1, 10)
	if err != nil || len(missing) != 1 || missing[0].Ref != first.Ref {
		t.Fatalf("first backfill page: %+v %v", missing, err)
	}
	if _, err := db.ApplyVectors(ctx, storeapi.VectorBatch{OperationID: "first-space", Partition: partition, Space: space1, Changes: []storeapi.VectorChange{{Snapshot: memory.VersionedRef{Ref: first.Ref, Version: 1}, Action: storeapi.IndexUpsert, Vector: []float32{1, 0}}}}); err != nil {
		t.Fatal(err)
	}
	missing, err = db.ListMissingVectors(ctx, space1, 10)
	if err != nil || len(missing) != 0 {
		t.Fatalf("completed backfill page: %+v %v", missing, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	space2 := embedding.Space{ID: "second-model", Dimensions: 3, Metric: embedding.MetricCosine}
	changed, err := Open(ctx, Config{Path: path, Space: space2, AllowSpaceChanges: true})
	if err != nil {
		t.Fatalf("change embedding space: %v", err)
	}
	defer changed.Close()
	missing, err = changed.ListMissingVectors(ctx, space2, 10)
	if err != nil || len(missing) != 1 || missing[0].Content != first.Content {
		t.Fatalf("changed-space backfill: %+v %v", missing, err)
	}
	var spaces int
	if err := changed.db.QueryRowContext(ctx, "SELECT count(DISTINCT space_id) FROM gm_vectors").Scan(&spaces); err != nil || spaces != 1 {
		t.Fatalf("old index not preserved: spaces=%d err=%v", spaces, err)
	}
}

func TestTextOnlySQLiteRecordsAndBM25SurviveReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "text-only.db")
	store, err := Open(ctx, Config{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	partition := testPartition("alice", "episodic")
	first := record("first", partition)
	first.Content = "Alice prefers Go for backend services"
	first.RecordedAt = time.Now().UTC()
	if _, err := store.Create(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := record("second", partition)
	second.Content = "Alice grows tomatoes"
	second.RecordedAt = first.RecordedAt.Add(time.Second)
	if _, err := store.Create(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openTest(t, path, embedding.Space{})
	listed, err := store.List(ctx, partition)
	if err != nil || len(listed) != 2 || listed[0].Ref.ID != second.Ref.ID {
		t.Fatalf("text-only list after reopen: %+v, %v", listed, err)
	}
	retriever, err := retrieve.NewBM25(retrieve.BM25Config{Repository: store})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := retriever.Retrieve(ctx, memory.RetrieveRequest{Query: memory.Query{Scope: partition.Scope, Text: "Go backend services", Limit: 2}, Layer: partition.Layer})
	if err != nil || len(hits) != 1 || hits[0].Memory.Ref.ID != first.Ref.ID {
		t.Fatalf("BM25 text search: %+v, %v", hits, err)
	}
	vectorQuery := storeapi.VectorQuery{Partition: partition, Space: embedding.Space{ID: "test", Dimensions: 2, Metric: embedding.MetricCosine}, Vector: []float32{1, 0}, Limit: 1}
	if _, err := store.SearchVector(ctx, vectorQuery); !errors.Is(err, memory.ErrCapability) {
		t.Fatalf("text-only database accepted vector search: %v", err)
	}
	if _, err := store.ApplyVectors(ctx, storeapi.VectorBatch{OperationID: "vector", Partition: partition, Space: vectorQuery.Space, Changes: []storeapi.VectorChange{{Snapshot: memory.VersionedRef{Ref: first.Ref, Version: 1}, Action: storeapi.IndexUpsert, Vector: []float32{1, 0}}}}); !errors.Is(err, memory.ErrCapability) {
		t.Fatalf("text-only database accepted vector write: %v", err)
	}
	if _, err := Open(ctx, Config{Path: filepath.Join(t.TempDir(), "partial.db"), Space: embedding.Space{ID: "partial"}}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("partial embedding space was accepted: %v", err)
	}
}
