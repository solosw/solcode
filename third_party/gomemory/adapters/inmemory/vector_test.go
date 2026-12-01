package inmemory_test

import (
	"context"
	"errors"
	"math"
	"reflect"
	"sync"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/inmemory"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/store"
)

func vectorSpace(metric embedding.Metric) embedding.Space {
	return embedding.Space{ID: "test-v1", Dimensions: 2, Metric: metric}
}

func newIndex(t *testing.T, space embedding.Space) *inmemory.VectorIndex {
	t.Helper()
	index, err := inmemory.NewVectorIndex(space)
	if err != nil {
		t.Fatal(err)
	}
	return index
}

func vectorChange(id string, version uint64, vector []float32) store.VectorChange {
	return store.VectorChange{Snapshot: memory.VersionedRef{Ref: commitRef(id), Version: version}, Action: store.IndexUpsert, Vector: vector}
}

func vectorBatch(space embedding.Space, changes ...store.VectorChange) store.VectorBatch {
	return store.VectorBatch{OperationID: "index-op", Partition: commitRef("unused").Partition, Space: space, Changes: changes}
}

func searchIndex(t *testing.T, index *inmemory.VectorIndex, space embedding.Space, limit int) store.VectorResult {
	t.Helper()
	result, err := index.SearchVector(context.Background(), store.VectorQuery{Partition: commitRef("unused").Partition, Space: space, Vector: []float32{1, 0}, Limit: limit})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestVectorMetricOrderingAndTies(t *testing.T) {
	for _, tc := range []struct {
		metric embedding.Metric
		ids    []string
		scores []float64
	}{
		{embedding.MetricCosine, []string{"a", "d", "b", "c"}, []float64{1, 1, 2 / math.Sqrt(5), 0}},
		{embedding.MetricDot, []string{"b", "a", "d", "c"}, []float64{2, 1, 1, 0}},
		{embedding.MetricEuclidean, []string{"a", "d", "b", "c"}, []float64{0, 0, math.Sqrt(2), math.Sqrt(2)}},
	} {
		t.Run(string(tc.metric), func(t *testing.T) {
			space := vectorSpace(tc.metric)
			index := newIndex(t, space)
			batch := vectorBatch(space, vectorChange("c", 1, []float32{0, 1}), vectorChange("d", 1, []float32{1, 0}), vectorChange("b", 1, []float32{2, 1}), vectorChange("a", 1, []float32{1, 0}))
			if _, err := index.ApplyVectors(context.Background(), batch); err != nil {
				t.Fatal(err)
			}
			result := searchIndex(t, index, space, 10)
			ids := make([]string, len(result.Hits))
			for i, hit := range result.Hits {
				ids[i] = hit.Snapshot.Ref.ID
				if math.Abs(hit.Score-tc.scores[i]) > 1e-12 {
					t.Fatalf("score at %d: %g != %g", i, hit.Score, tc.scores[i])
				}
			}
			if !reflect.DeepEqual(ids, tc.ids) || result.Space != space {
				t.Fatalf("order: %v, want %v", ids, tc.ids)
			}
			if limited := searchIndex(t, index, space, 2); len(limited.Hits) != 2 || limited.Hits[1].Snapshot.Ref.ID != tc.ids[1] {
				t.Fatalf("limit: %+v", limited)
			}
		})
	}
}

func TestVectorVersionsCopiesAndDeletionWatermark(t *testing.T) {
	space, ctx := vectorSpace(embedding.MetricDot), context.Background()
	index := newIndex(t, space)
	change := vectorChange("target", 1, []float32{1, 0})
	apply := func(change store.VectorChange, want store.IndexStatus, cause error) {
		t.Helper()
		result, err := index.ApplyVectors(ctx, vectorBatch(space, change))
		if (cause == nil && err != nil) || (cause != nil && !errors.Is(err, cause)) || len(result.Outcomes) != 1 || result.Outcomes[0].Snapshot != change.Snapshot || result.Outcomes[0].Status != want || result.OperationID != "index-op" {
			t.Fatalf("index result: %+v, %v (want %s, %v)", result, err, want, cause)
		}
	}
	apply(change, store.IndexApplied, nil)
	change.Vector[0] = 99
	first := searchIndex(t, index, space, 10)
	if first.Hits[0].Score != 1 {
		t.Fatalf("input vector aliased: %+v", first)
	}
	first.Hits[0].Snapshot.Ref.ID = "mutated"
	change.Vector[0] = 1
	apply(change, store.IndexApplied, nil)
	change.Vector[0] = 2
	apply(change, store.IndexRejected, store.ErrIndexRejected)
	if result := searchIndex(t, index, space, 10); result.Hits[0].Score != 1 || result.Hits[0].Snapshot.Ref.ID != "target" {
		t.Fatalf("same-version conflict or result mutation modified index: %+v", result)
	}
	remove := vectorChange("target", 2, nil)
	remove.Action = store.IndexRemove
	apply(remove, store.IndexApplied, nil)
	apply(remove, store.IndexApplied, nil)
	change.Vector[0] = 1
	apply(change, store.IndexStale, store.ErrConflict)
	change.Snapshot.Version = 2
	apply(change, store.IndexRejected, store.ErrIndexRejected)
	if result := searchIndex(t, index, space, 10); len(result.Hits) != 0 {
		t.Fatalf("removed record resurrected: %+v", result)
	}
	change.Snapshot.Version = 3
	apply(change, store.IndexApplied, nil)
	apply(remove, store.IndexStale, store.ErrConflict)
	if result := searchIndex(t, index, space, 10); len(result.Hits) != 1 || result.Hits[0].Snapshot.Version != 3 {
		t.Fatalf("stale remove deleted current record: %+v", result)
	}
}

func TestVectorExactPartitionAndSpace(t *testing.T) {
	space, ctx := vectorSpace(embedding.MetricCosine), context.Background()
	index := newIndex(t, space)
	original := vectorChange("shared", 1, []float32{1, 0})
	variants := make([]store.VectorChange, 5)
	for i := range variants {
		variants[i] = original
	}
	variants[0].Snapshot.Ref.Partition.Scope.Tenant = "other"
	variants[1].Snapshot.Ref.Partition.Scope.Namespace = "other"
	variants[2].Snapshot.Ref.Partition.Scope.OwnerType = "other"
	variants[3].Snapshot.Ref.Partition.Scope.OwnerID = "other"
	variants[4].Snapshot.Ref.Partition.Layer = "other"
	for _, change := range append(variants, original) {
		batch := vectorBatch(space, change)
		batch.Partition = change.Snapshot.Ref.Partition
		if _, err := index.ApplyVectors(ctx, batch); err != nil {
			t.Fatal(err)
		}
		result, err := index.SearchVector(ctx, store.VectorQuery{Partition: batch.Partition, Space: space, Vector: []float32{1, 0}, Limit: 10})
		if err != nil || len(result.Hits) != 1 || result.Hits[0].Snapshot.Ref != change.Snapshot.Ref {
			t.Fatalf("partition leak: %+v, %v", result, err)
		}
	}
	otherSpace := space
	otherSpace.ID = "other-v1"
	if _, err := index.SearchVector(ctx, store.VectorQuery{Partition: original.Snapshot.Ref.Partition, Space: otherSpace, Vector: []float32{1, 0}, Limit: 10}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("unknown space: %v", err)
	}
	if _, err := index.ApplyVectors(ctx, vectorBatch(otherSpace, original)); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("foreign space accepted: %v", err)
	}
}

func TestVectorWholeBatchValidationAndCancellation(t *testing.T) {
	space, ctx := vectorSpace(embedding.MetricCosine), context.Background()
	for _, invalid := range []store.VectorChange{
		vectorChange("bad", 1, []float32{1}),
		vectorChange("bad", 1, []float32{0, 0}),
		vectorChange("bad", 1, []float32{float32(math.Inf(1)), 1}),
		vectorChange("bad", 1, []float32{float32(math.NaN()), 1}),
		vectorChange("bad", 0, []float32{1, 0}),
		{Snapshot: memory.VersionedRef{Ref: commitRef("bad"), Version: 1}, Action: store.IndexRemove, Vector: []float32{1, 0}},
	} {
		index := newIndex(t, space)
		result, err := index.ApplyVectors(ctx, vectorBatch(space, vectorChange("good", 1, []float32{1, 0}), invalid))
		if !errors.Is(err, memory.ErrInvalid) || len(result.Outcomes) != 2 || result.Outcomes[0].Status != store.IndexRejected {
			t.Fatalf("invalid tail: %+v, %v", result, err)
		}
		if result := searchIndex(t, index, space, 10); len(result.Hits) != 0 {
			t.Fatalf("invalid tail allowed valid head: %+v", result)
		}
	}
	index := newIndex(t, space)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := index.ApplyVectors(cancelled, vectorBatch(space, vectorChange("cancelled", 1, []float32{1, 0}))); !errors.Is(err, context.Canceled) {
		t.Fatalf("apply cancellation: %v", err)
	}
	query := store.VectorQuery{Partition: commitRef("unused").Partition, Space: space, Vector: []float32{1, 0}, Limit: 10}
	if _, err := index.SearchVector(cancelled, query); !errors.Is(err, context.Canceled) {
		t.Fatalf("search cancellation: %v", err)
	}
	for _, vector := range [][]float32{{}, {0, 0}, {1}, {float32(math.NaN()), 0}} {
		query.Vector = vector
		if _, err := index.SearchVector(ctx, query); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid query vector: %v", err)
		}
	}
	query.Vector, query.Limit = []float32{1, 0}, 0
	if _, err := index.SearchVector(ctx, query); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("zero query limit: %v", err)
	}
	if _, err := inmemory.NewVectorIndex(embedding.Space{}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("invalid constructor space: %v", err)
	}
	var unconfigured inmemory.VectorIndex
	if _, err := unconfigured.ApplyVectors(ctx, vectorBatch(space, vectorChange("a", 1, []float32{1, 0}))); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("zero index: %v", err)
	}
}

func TestVectorConcurrentMonotonicUpdates(t *testing.T) {
	space, ctx := vectorSpace(embedding.MetricDot), context.Background()
	index := newIndex(t, space)
	const count = 32
	var wg sync.WaitGroup
	failures := make(chan error, count)
	for i := 1; i <= count; i++ {
		wg.Add(1)
		go func(version int) {
			defer wg.Done()
			_, err := index.ApplyVectors(ctx, vectorBatch(space, vectorChange("shared", uint64(version), []float32{float32(version), 1})))
			if err != nil && !errors.Is(err, store.ErrConflict) {
				failures <- err
			}
			_, err = index.SearchVector(ctx, store.VectorQuery{Partition: commitRef("unused").Partition, Space: space, Vector: []float32{1, 0}, Limit: 10})
			if err != nil {
				failures <- err
			}
		}(i)
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	result := searchIndex(t, index, space, 10)
	if len(result.Hits) != 1 || result.Hits[0].Snapshot.Version != count || result.Hits[0].Score != count {
		t.Fatalf("lost newest index version: %+v", result)
	}
}

func TestVectorPartialVersionFailure(t *testing.T) {
	space, ctx := vectorSpace(embedding.MetricDot), context.Background()
	index := newIndex(t, space)
	if _, err := index.ApplyVectors(ctx, vectorBatch(space, vectorChange("stale", 3, []float32{3, 0}))); err != nil {
		t.Fatal(err)
	}
	result, err := index.ApplyVectors(ctx, vectorBatch(space, vectorChange("stale", 2, []float32{2, 0}), vectorChange("good", 1, []float32{1, 0})))
	if !errors.Is(err, store.ErrConflict) || result.Outcomes[0].Status != store.IndexStale || result.Outcomes[1].Status != store.IndexApplied {
		t.Fatalf("partial vector batch: %+v, %v", result, err)
	}
	if got := searchIndex(t, index, space, 10); len(got.Hits) != 2 {
		t.Fatalf("valid index update lost: %+v", got)
	}
}
