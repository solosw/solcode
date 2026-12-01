package write_test

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/store"
	"github.com/solosw/gomemory/write"
)

type vectorEmbedder struct {
	embed func(context.Context, embedding.Request) (embedding.Result, error)
}

func (f vectorEmbedder) Space(context.Context) (embedding.Space, error) {
	return embedding.Space{ID: "unrelated-default", Dimensions: 3, Metric: embedding.MetricDot}, nil
}

func (f vectorEmbedder) Embed(ctx context.Context, req embedding.Request) (embedding.Result, error) {
	return f.embed(ctx, req)
}

type vectorWriterFunc func(context.Context, store.VectorBatch) (store.IndexResult, error)

func (f vectorWriterFunc) ApplyVectors(ctx context.Context, req store.VectorBatch) (store.IndexResult, error) {
	return f(ctx, req)
}

func vectorSpace() embedding.Space {
	return embedding.Space{ID: "pinned-document-query-v2", Dimensions: 2, Metric: embedding.MetricCosine}
}

func vectorPartition() memory.Partition {
	return memory.Partition{Scope: memory.Scope{Tenant: "tenant", Namespace: "app", OwnerType: "user", OwnerID: "alice"}, Layer: "facts"}
}

func vectorRecord(id string, version uint64, status memory.Status) memory.Memory {
	return memory.Memory{Ref: memory.MemoryRef{Partition: vectorPartition(), ID: id}, Content: id, Version: version, Status: status}
}

func vectorRequest(records ...memory.Memory) write.IndexRequest {
	return write.IndexRequest{OperationID: "operation-1", Partition: vectorPartition(), Memories: records}
}

func vectorApplied(batch store.VectorBatch) store.IndexResult {
	result := store.IndexResult{OperationID: batch.OperationID}
	for _, change := range batch.Changes {
		result.Outcomes = append(result.Outcomes, store.IndexOutcome{Snapshot: change.Snapshot, Status: store.IndexApplied})
	}
	return result
}

func vectorNew(t *testing.T, model embedding.Embedder, writer store.VectorWriter) *write.VectorIndexer {
	t.Helper()
	indexer, err := write.NewVectorIndexer(write.VectorIndexConfig{Embedder: model, Space: vectorSpace(), Writer: writer})
	if err != nil {
		t.Fatal(err)
	}
	return indexer
}

func TestVectorIndexerPinsDocumentPurposeAndPreservesOriginalRecordPositions(t *testing.T) {
	records := []memory.Memory{
		vectorRecord("deleted", 3, memory.StatusDeleted),
		vectorRecord("alpha", 1, memory.StatusActive),
		vectorRecord("superseded", 4, memory.StatusSuperseded),
		vectorRecord("beta", 2, memory.StatusActive),
	}
	embedded, applied := 0, 0
	model := vectorEmbedder{embed: func(_ context.Context, req embedding.Request) (embedding.Result, error) {
		embedded++
		if req.Purpose != embedding.PurposeDocument || req.Space != vectorSpace() || !reflect.DeepEqual(req.Texts, []string{"alpha", "beta"}) {
			t.Fatalf("document encoding contract: %+v", req)
		}
		return embedding.Result{Space: req.Space, Vectors: [][]float32{{1, 2}, {3, 4}}}, nil
	}}
	writer := vectorWriterFunc(func(_ context.Context, batch store.VectorBatch) (store.IndexResult, error) {
		applied++
		if batch.Space != vectorSpace() || batch.Partition != vectorPartition() || batch.OperationID != "operation-1" || len(batch.Changes) != len(records) {
			t.Fatalf("index batch lost scope/space/alignment: %+v", batch)
		}
		for i, change := range batch.Changes {
			if change.Snapshot != (memory.VersionedRef{Ref: records[i].Ref, Version: records[i].Version}) {
				t.Fatalf("record %d moved: %+v", i, change)
			}
			switch i {
			case 0, 2:
				if change.Action != store.IndexRemove || len(change.Vector) != 0 {
					t.Fatalf("inactive record must remove without vector: %+v", change)
				}
			case 1:
				if change.Action != store.IndexUpsert || !reflect.DeepEqual(change.Vector, []float32{1, 2}) {
					t.Fatalf("alpha vector assigned to wrong position: %+v", change)
				}
			case 3:
				if change.Action != store.IndexUpsert || !reflect.DeepEqual(change.Vector, []float32{3, 4}) {
					t.Fatalf("beta vector assigned to wrong position: %+v", change)
				}
			}
		}
		return vectorApplied(batch), nil
	})
	req := vectorRequest(records...)
	receipt, err := vectorNew(t, model, writer).Index(context.Background(), req)
	if err != nil || receipt.State != write.IndexSearchable || embedded != 1 || applied != 1 {
		t.Fatalf("indexing failed: %+v, %v, embeds=%d applies=%d", receipt, err, embedded, applied)
	}
	if err := receipt.ValidateFor(req); err != nil {
		t.Fatalf("successful receipt is not complete: %v", err)
	}
}

func TestVectorIndexerPureRemovalsDoNotCallEmbedder(t *testing.T) {
	model := vectorEmbedder{embed: func(context.Context, embedding.Request) (embedding.Result, error) {
		t.Fatal("pure removals invoked model")
		return embedding.Result{}, nil
	}}
	applied := false
	writer := vectorWriterFunc(func(_ context.Context, batch store.VectorBatch) (store.IndexResult, error) {
		applied = true
		if len(batch.Changes) != 2 {
			t.Fatalf("removal batch incomplete: %+v", batch)
		}
		for _, change := range batch.Changes {
			if change.Action != store.IndexRemove || len(change.Vector) != 0 {
				t.Fatalf("removal carried a vector: %+v", change)
			}
		}
		return vectorApplied(batch), nil
	})
	receipt, err := vectorNew(t, model, writer).Index(context.Background(), vectorRequest(
		vectorRecord("deleted", 2, memory.StatusDeleted), vectorRecord("superseded", 3, memory.StatusSuperseded),
	))
	if err != nil || receipt.State != write.IndexSearchable || !applied {
		t.Fatalf("pure removal did not apply: %+v, %v", receipt, err)
	}
}

func TestVectorIndexerRejectsInvalidModelBatchBeforeIndexWrite(t *testing.T) {
	space := vectorSpace()
	other := space
	other.ID = "wrong-model-config"
	cases := []struct {
		name   string
		result embedding.Result
	}{
		{"space", embedding.Result{Space: other, Vectors: [][]float32{{1, 2}, {3, 4}}}},
		{"missing", embedding.Result{Space: space, Vectors: [][]float32{{1, 2}}}},
		{"extra", embedding.Result{Space: space, Vectors: [][]float32{{1, 2}, {3, 4}, {5, 6}}}},
		{"dimension", embedding.Result{Space: space, Vectors: [][]float32{{1}, {3, 4}}}},
		{"nan", embedding.Result{Space: space, Vectors: [][]float32{{1, 2}, {float32(math.NaN()), 4}}}},
		{"infinite", embedding.Result{Space: space, Vectors: [][]float32{{1, float32(math.Inf(-1))}, {3, 4}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := vectorEmbedder{embed: func(context.Context, embedding.Request) (embedding.Result, error) { return tc.result, nil }}
			applied := false
			writer := vectorWriterFunc(func(context.Context, store.VectorBatch) (store.IndexResult, error) {
				applied = true
				return store.IndexResult{}, nil
			})
			receipt, err := vectorNew(t, model, writer).Index(context.Background(), vectorRequest(vectorRecord("a", 1, memory.StatusActive), vectorRecord("b", 1, memory.StatusActive)))
			if !errors.Is(err, memory.ErrInvalid) || applied || receipt.State == write.IndexSearchable {
				t.Fatalf("invalid batch reached index: %+v, %v, applied=%v", receipt, err, applied)
			}
		})
	}
}

func TestVectorIndexerDoesNotCertifyFailedOrUnknownAcknowledgements(t *testing.T) {
	failure := errors.New("backend acknowledgement failed")
	cases := []struct {
		name     string
		alter    func(*store.IndexResult)
		applyErr error
		cause    error
	}{
		{name: "unknown", alter: func(r *store.IndexResult) { r.Outcomes[0].Status = store.IndexUnknown }, cause: store.ErrIndexOutcomeUnknown},
		{name: "rejected", alter: func(r *store.IndexResult) { r.Outcomes[0].Status = store.IndexRejected }, cause: store.ErrIndexRejected},
		{name: "stale", alter: func(r *store.IndexResult) { r.Outcomes[0].Status = store.IndexStale }, cause: store.ErrConflict},
		{name: "unrecognized", alter: func(r *store.IndexResult) { r.Outcomes[0].Status = store.IndexStatus("unexpected") }},
		{name: "outcome-error", alter: func(r *store.IndexResult) { r.Outcomes[0].Err = failure }, cause: failure},
		{name: "apply-error", applyErr: failure, cause: failure},
		{name: "wrong-operation", alter: func(r *store.IndexResult) { r.OperationID = "other-operation" }, cause: memory.ErrInvalid},
		{name: "missing-outcome", alter: func(r *store.IndexResult) { r.Outcomes = nil }, cause: memory.ErrInvalid},
		{name: "wrong-version", alter: func(r *store.IndexResult) { r.Outcomes[0].Snapshot.Version++ }, cause: memory.ErrInvalid},
		{name: "wrong-scope", alter: func(r *store.IndexResult) { r.Outcomes[0].Snapshot.Ref.Partition.Scope.OwnerID = "bob" }, cause: memory.ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := vectorEmbedder{embed: func(_ context.Context, req embedding.Request) (embedding.Result, error) {
				return embedding.Result{Space: req.Space, Vectors: [][]float32{{1, 2}}}, nil
			}}
			writer := vectorWriterFunc(func(_ context.Context, batch store.VectorBatch) (store.IndexResult, error) {
				result := vectorApplied(batch)
				if tc.alter != nil {
					tc.alter(&result)
				}
				return result, tc.applyErr
			})
			receipt, err := vectorNew(t, model, writer).Index(context.Background(), vectorRequest(vectorRecord("a", 1, memory.StatusActive)))
			if err == nil || receipt.State == write.IndexSearchable {
				t.Fatalf("bad acknowledgement certified searchable: %+v, %v", receipt, err)
			}
			if tc.name != "stale" && errors.Is(err, store.ErrConflict) {
				t.Fatalf("non-conflict index result misclassified: %v", err)
			}
			if tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("original cause lost: %v; want %v", err, tc.cause)
			}
		})
	}
}

func TestVectorIndexerRejectsForeignOrDuplicateTargetsBeforeModelAndIndex(t *testing.T) {
	valid := vectorRecord("a", 1, memory.StatusActive)
	foreign := valid
	foreign.Ref.Partition.Scope.OwnerID = "bob"
	for _, records := range [][]memory.Memory{{foreign}, {valid, valid}} {
		embedded, applied := false, false
		model := vectorEmbedder{embed: func(context.Context, embedding.Request) (embedding.Result, error) {
			embedded = true
			return embedding.Result{}, nil
		}}
		writer := vectorWriterFunc(func(context.Context, store.VectorBatch) (store.IndexResult, error) {
			applied = true
			return store.IndexResult{}, nil
		})
		receipt, err := vectorNew(t, model, writer).Index(context.Background(), vectorRequest(records...))
		if !errors.Is(err, memory.ErrInvalid) || embedded || applied || receipt.State == write.IndexSearchable {
			t.Fatalf("invalid target reached provider: %+v, %v, embedded=%v applied=%v", receipt, err, embedded, applied)
		}
	}
}
