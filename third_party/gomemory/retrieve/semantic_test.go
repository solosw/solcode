package retrieve_test

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/store"
)

type semanticEmbedder struct {
	embed func(context.Context, embedding.Request) (embedding.Result, error)
}

func (f semanticEmbedder) Space(context.Context) (embedding.Space, error) {
	// An advertised default must not silently replace the configured space.
	return embedding.Space{ID: "another-model", Dimensions: 3, Metric: embedding.MetricDot}, nil
}

func (f semanticEmbedder) Embed(ctx context.Context, req embedding.Request) (embedding.Result, error) {
	return f.embed(ctx, req)
}

type semanticSearcherFunc func(context.Context, store.VectorQuery) (store.VectorResult, error)

func (f semanticSearcherFunc) SearchVector(ctx context.Context, req store.VectorQuery) (store.VectorResult, error) {
	return f(ctx, req)
}

type semanticReaderFunc func(context.Context, memory.MemoryRef) (memory.Memory, error)

func (f semanticReaderFunc) Get(ctx context.Context, ref memory.MemoryRef) (memory.Memory, error) {
	return f(ctx, ref)
}

func semanticSpace() embedding.Space {
	return embedding.Space{ID: "pinned-model-v2", Dimensions: 2, Metric: embedding.MetricEuclidean}
}

func semanticPartition() memory.Partition {
	return memory.Partition{Scope: memory.Scope{Tenant: "tenant", Namespace: "app", OwnerType: "user", OwnerID: "alice"}, Layer: "facts"}
}

func semanticRecord(id string, version uint64) memory.Memory {
	return memory.Memory{Ref: memory.MemoryRef{Partition: semanticPartition(), ID: id}, Content: id,
		Version: version, Status: memory.StatusActive}
}

func semanticHit(record memory.Memory) store.Hit {
	return store.Hit{Snapshot: memory.VersionedRef{Ref: record.Ref, Version: record.Version}, Score: 0.25}
}

func semanticRequest() memory.RetrieveRequest {
	return memory.RetrieveRequest{Query: memory.Query{Scope: semanticPartition().Scope, Text: "query text", Limit: 5}, Layer: semanticPartition().Layer}
}

func semanticValidModel() semanticEmbedder {
	return semanticEmbedder{embed: func(_ context.Context, req embedding.Request) (embedding.Result, error) {
		return embedding.Result{Space: req.Space, Vectors: [][]float32{{1, 2}}}, nil
	}}
}

func semanticNew(t *testing.T, model embedding.Embedder, search store.VectorSearcher, reader store.Reader) *retrieve.Semantic {
	t.Helper()
	retriever, err := retrieve.NewSemantic(retrieve.SemanticConfig{
		Embedder: model, Space: semanticSpace(), Index: search, Reader: reader, SearchLimit: 12,
	})
	if err != nil {
		t.Fatal(err)
	}
	return retriever
}

func TestSemanticPinsQueryPurposeSpaceAndSearchBoundary(t *testing.T) {
	record := semanticRecord("current", 3)
	var embedded, searched, read int
	model := semanticEmbedder{embed: func(_ context.Context, req embedding.Request) (embedding.Result, error) {
		embedded++
		if req.Purpose != embedding.PurposeQuery || req.Space != semanticSpace() || !reflect.DeepEqual(req.Texts, []string{"query text"}) {
			t.Fatalf("query encoding contract: %+v", req)
		}
		return embedding.Result{Space: req.Space, Vectors: [][]float32{{1, 2}}}, nil
	}}
	search := semanticSearcherFunc(func(_ context.Context, req store.VectorQuery) (store.VectorResult, error) {
		searched++
		if req.Space != semanticSpace() || req.Partition != semanticPartition() || req.Limit != 12 || !reflect.DeepEqual(req.Vector, []float32{1, 2}) {
			t.Fatalf("search lost configured boundary/vector: %+v", req)
		}
		return store.VectorResult{Space: req.Space, Hits: []store.Hit{semanticHit(record), semanticHit(record)}}, nil
	})
	reader := semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		read++
		if ref != record.Ref {
			t.Fatalf("unexpected lookup: %+v", ref)
		}
		return record, nil
	})
	result, err := semanticNew(t, model, search, reader).Retrieve(context.Background(), semanticRequest())
	if err != nil || len(result) != 1 {
		t.Fatalf("recall: %+v, %v", result, err)
	}
	if result[0].Memory.Ref != record.Ref || result[0].Memory.Version != 3 || result[0].Channel != "vector" || result[0].RawScore != 0.25 {
		t.Fatalf("lost authoritative snapshot or changed raw distance: %+v", result[0])
	}
	if embedded != 1 || searched != 1 || read != 1 {
		t.Fatalf("unexpected calls: embed=%d search=%d read=%d", embedded, searched, read)
	}
}

func TestSemanticRejectsInvalidEmbeddingBeforeSearching(t *testing.T) {
	space := semanticSpace()
	other := space
	other.ID = "different-config"
	cases := []struct {
		name   string
		result embedding.Result
	}{
		{"space", embedding.Result{Space: other, Vectors: [][]float32{{1, 2}}}},
		{"missing-vector", embedding.Result{Space: space}},
		{"extra-vector", embedding.Result{Space: space, Vectors: [][]float32{{1, 2}, {3, 4}}}},
		{"dimension", embedding.Result{Space: space, Vectors: [][]float32{{1}}}},
		{"nan", embedding.Result{Space: space, Vectors: [][]float32{{float32(math.NaN()), 2}}}},
		{"infinite", embedding.Result{Space: space, Vectors: [][]float32{{1, float32(math.Inf(1))}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := semanticEmbedder{embed: func(context.Context, embedding.Request) (embedding.Result, error) { return tc.result, nil }}
			searched := false
			search := semanticSearcherFunc(func(context.Context, store.VectorQuery) (store.VectorResult, error) {
				searched = true
				return store.VectorResult{}, nil
			})
			reader := semanticReaderFunc(func(context.Context, memory.MemoryRef) (memory.Memory, error) {
				t.Fatal("invalid vector reached reader")
				return memory.Memory{}, nil
			})
			result, err := semanticNew(t, model, search, reader).Retrieve(context.Background(), semanticRequest())
			if !errors.Is(err, memory.ErrInvalid) || len(result) != 0 || searched {
				t.Fatalf("invalid batch reached index: %+v, %v, searched=%v", result, err, searched)
			}
		})
	}
}

func TestSemanticRejectsIndexSpaceMismatchBeforeHydration(t *testing.T) {
	failure := errors.New("partial index response")
	spaces := []embedding.Space{semanticSpace(), semanticSpace(), semanticSpace()}
	spaces[0].ID = "other-version"
	spaces[1].Dimensions++
	spaces[2].Metric = embedding.MetricCosine
	for _, space := range spaces {
		search := semanticSearcherFunc(func(context.Context, store.VectorQuery) (store.VectorResult, error) {
			return store.VectorResult{Space: space, Hits: []store.Hit{semanticHit(semanticRecord("must-not-read", 1))}}, failure
		})
		read := false
		reader := semanticReaderFunc(func(context.Context, memory.MemoryRef) (memory.Memory, error) {
			read = true
			return memory.Memory{}, nil
		})
		result, err := semanticNew(t, semanticValidModel(), search, reader).Retrieve(context.Background(), semanticRequest())
		if !errors.Is(err, memory.ErrInvalid) || !errors.Is(err, failure) || len(result) != 0 || read {
			t.Fatalf("incompatible space accepted: %+v, %v, read=%v", result, err, read)
		}
	}
}

func TestSemanticFiltersMissingExpiredDeletedAndStaleSnapshots(t *testing.T) {
	expired, deleted, superseded := semanticRecord("expired", 2), semanticRecord("deleted", 2), semanticRecord("superseded", 2)
	past := time.Now().Add(-24 * time.Hour)
	expired.ExpiresAt = &past
	deleted.Status = memory.StatusDeleted
	superseded.Status = memory.StatusSuperseded
	staleHit, current := semanticRecord("updated", 1), semanticRecord("updated", 2)
	missing, valid := semanticRecord("missing", 1), semanticRecord("valid", 4)
	records := map[memory.MemoryRef]memory.Memory{expired.Ref: expired, deleted.Ref: deleted, superseded.Ref: superseded, current.Ref: current, valid.Ref: valid}
	var hits []store.Hit
	for _, record := range []memory.Memory{expired, deleted, superseded, staleHit, missing, valid} {
		hits = append(hits, semanticHit(record))
	}
	search := semanticSearcherFunc(func(_ context.Context, req store.VectorQuery) (store.VectorResult, error) {
		return store.VectorResult{Space: req.Space, Hits: hits}, nil
	})
	reader := semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		record, ok := records[ref]
		if !ok {
			return memory.Memory{}, memory.ErrNotFound
		}
		return record, nil
	})
	result, err := semanticNew(t, semanticValidModel(), search, reader).Retrieve(context.Background(), semanticRequest())
	if err != nil || len(result) != 1 || result[0].Memory.Ref != valid.Ref || result[0].Memory.Version != valid.Version {
		t.Fatalf("invalid/stale index payload escaped rehydration: %+v, %v", result, err)
	}
}

func TestSemanticForeignHitsNeverReachReader(t *testing.T) {
	valid := semanticRecord("valid", 1)
	variants := make([]memory.Memory, 5)
	for i := range variants {
		variants[i] = semanticRecord("foreign", 1)
	}
	variants[0].Ref.Partition.Scope.Tenant = "other"
	variants[1].Ref.Partition.Scope.Namespace = "other"
	variants[2].Ref.Partition.Scope.OwnerType = "project"
	variants[3].Ref.Partition.Scope.OwnerID = "bob"
	variants[4].Ref.Partition.Layer = "other"
	var hits []store.Hit
	for _, record := range variants {
		hits = append(hits, semanticHit(record))
	}
	hits = append(hits, semanticHit(valid))
	search := semanticSearcherFunc(func(_ context.Context, req store.VectorQuery) (store.VectorResult, error) {
		return store.VectorResult{Space: req.Space, Hits: hits}, nil
	})
	calls := 0
	reader := semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		calls++
		if ref != valid.Ref {
			t.Fatalf("cross-scope/layer reference reached Reader.Get: %+v", ref)
		}
		return valid, nil
	})
	result, err := semanticNew(t, semanticValidModel(), search, reader).Retrieve(context.Background(), semanticRequest())
	if !errors.Is(err, memory.ErrInvalid) || calls != 1 || len(result) != 1 || result[0].Memory.Ref != valid.Ref {
		t.Fatalf("foreign hit handling: %+v, %v, calls=%d", result, err, calls)
	}
}

func TestSemanticPartialErrorsRetainValidCandidatesAndCauses(t *testing.T) {
	searchFailure, readFailure := errors.New("one index shard failed"), errors.New("authoritative read failed")
	broken, valid := semanticRecord("broken", 1), semanticRecord("valid", 2)
	search := semanticSearcherFunc(func(_ context.Context, req store.VectorQuery) (store.VectorResult, error) {
		return store.VectorResult{Space: req.Space, Hits: []store.Hit{semanticHit(broken), semanticHit(valid)}}, searchFailure
	})
	reader := semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		if ref == broken.Ref {
			return memory.Memory{}, readFailure
		}
		return valid, nil
	})
	result, err := semanticNew(t, semanticValidModel(), search, reader).Retrieve(context.Background(), semanticRequest())
	if !errors.Is(err, searchFailure) || !errors.Is(err, readFailure) || len(result) != 1 || result[0].Memory.Ref != valid.Ref {
		t.Fatalf("partial candidates or original error chain lost: %+v, %v", result, err)
	}
}
