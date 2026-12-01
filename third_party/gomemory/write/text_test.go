package write_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
	"github.com/solosw/gomemory/write"
)

type textWriterFunc func(context.Context, store.TextBatch) (store.IndexResult, error)

func (f textWriterFunc) ApplyText(ctx context.Context, batch store.TextBatch) (store.IndexResult, error) {
	return f(ctx, batch)
}

func textRequest() write.IndexRequest {
	partition := memory.Partition{Scope: memory.Scope{Tenant: "t", Namespace: "app", OwnerType: "user", OwnerID: "a"}, Layer: "facts"}
	return write.IndexRequest{OperationID: "op", Partition: partition, Memories: []memory.Memory{{
		Ref: memory.MemoryRef{Partition: partition, ID: "one"}, Version: 2, Status: memory.StatusActive, Content: "original text",
	}}}
}

func textApplied(batch store.TextBatch) store.IndexResult {
	result := store.IndexResult{OperationID: batch.OperationID}
	for _, change := range batch.Changes {
		result.Outcomes = append(result.Outcomes, store.IndexOutcome{Snapshot: change.Snapshot, Status: store.IndexApplied})
	}
	return result
}

func textIndexer(t *testing.T, writer textWriterFunc) *write.TextIndexer {
	t.Helper()
	indexer, err := write.NewTextIndexer(write.TextIndexConfig{Writer: writer})
	if err != nil {
		t.Fatal(err)
	}
	return indexer
}

func TestTextIndexerMapsCommittedSnapshotsWithoutModels(t *testing.T) {
	req := textRequest()
	for _, status := range []memory.Status{memory.StatusDeleted, memory.StatusSuperseded} {
		record := req.Memories[0].Clone()
		record.Ref.ID, record.Status = string(status), status
		req.Memories = append(req.Memories, record)
	}
	original := make([]memory.Memory, len(req.Memories))
	copy(original, req.Memories)
	calls := 0
	indexer := textIndexer(t, func(_ context.Context, batch store.TextBatch) (store.IndexResult, error) {
		calls++
		if err := batch.Validate(); err != nil {
			t.Fatal(err)
		}
		if batch.OperationID != req.OperationID || batch.Partition != req.Partition || len(batch.Changes) != 3 {
			t.Fatalf("lost scope or alignment: %+v", batch)
		}
		for i, change := range batch.Changes {
			if change.Snapshot != (memory.VersionedRef{Ref: req.Memories[i].Ref, Version: req.Memories[i].Version}) {
				t.Fatalf("changed snapshot: %+v", change)
			}
			if i == 0 {
				if change.Action != store.IndexUpsert || change.Text != req.Memories[i].Content {
					t.Fatalf("upsert lost original text: %+v", change)
				}
			} else if change.Action != store.IndexRemove || change.Text != "" {
				t.Fatalf("inactive record was not removed: %+v", change)
			}
		}
		return textApplied(batch), nil
	})
	receipt, err := indexer.Index(context.Background(), req)
	if err != nil || calls != 1 || receipt.State != write.IndexSearchable || receipt.ValidateFor(req) != nil {
		t.Fatalf("indexing failed: %+v %v calls=%d", receipt, err, calls)
	}
	if !reflect.DeepEqual(original, req.Memories) {
		t.Fatal("request was modified")
	}
}

func TestTextIndexerRejectsBeforeExternalWrite(t *testing.T) {
	if _, err := write.NewTextIndexer(write.TextIndexConfig{}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("missing writer accepted: %v", err)
	}
	indexer := textIndexer(t, func(context.Context, store.TextBatch) (store.IndexResult, error) {
		t.Fatal("invalid request reached backend")
		return store.IndexResult{}, nil
	})
	cases := map[string]func(*write.IndexRequest){
		"operation": func(r *write.IndexRequest) { r.OperationID = " " },
		"empty":     func(r *write.IndexRequest) { r.Memories = nil },
		"partition": func(r *write.IndexRequest) { r.Partition.Scope.Tenant = "" },
		"foreign":   func(r *write.IndexRequest) { r.Memories[0].Ref.Partition.Layer = "other" },
		"duplicate": func(r *write.IndexRequest) { r.Memories = append(r.Memories, r.Memories[0]) },
		"version":   func(r *write.IndexRequest) { r.Memories[0].Version = 0 },
		"status":    func(r *write.IndexRequest) { r.Memories[0].Status = "unknown" },
		"content":   func(r *write.IndexRequest) { r.Memories[0].Content = " " },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := textRequest()
			mutate(&req)
			receipt, err := indexer.Index(context.Background(), req)
			if !errors.Is(err, memory.ErrInvalid) || receipt.State != write.IndexFailed {
				t.Fatalf("invalid request: %+v %v", receipt, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if receipt, err := indexer.Index(ctx, textRequest()); !errors.Is(err, context.Canceled) || receipt.State != write.IndexFailed {
		t.Fatalf("pre-write cancellation: %+v %v", receipt, err)
	}
}

func TestTextIndexerPreservesOutcomeClassificationAndErrors(t *testing.T) {
	cause := errors.New("backend failure")
	for _, tc := range []struct {
		status         store.IndexStatus
		state          write.IndexState
		classification error
	}{
		{store.IndexRejected, write.IndexFailed, store.ErrIndexRejected},
		{store.IndexStale, write.IndexFailed, store.ErrConflict},
		{store.IndexUnknown, write.IndexIndeterminate, store.ErrIndexOutcomeUnknown},
		{store.IndexStatus("invalid"), write.IndexIndeterminate, memory.ErrInvalid},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			indexer := textIndexer(t, func(_ context.Context, batch store.TextBatch) (store.IndexResult, error) {
				result := textApplied(batch)
				result.Outcomes[0].Status, result.Outcomes[0].Err = tc.status, cause
				return result, nil
			})
			receipt, err := indexer.Index(context.Background(), textRequest())
			if receipt.State != tc.state || !errors.Is(err, cause) || !errors.Is(err, tc.classification) {
				t.Fatalf("lost outcome classification: %+v %v", receipt, err)
			}
			if tc.status != store.IndexStale && errors.Is(err, store.ErrConflict) {
				t.Fatalf("non-conflict mislabeled: %v", err)
			}
		})
	}
}

func TestTextIndexerCannotClaimSearchableWithMalformedOrUncertainReceipt(t *testing.T) {
	cause := errors.New("transport failed")
	cases := map[string]func(*store.IndexResult) error{
		"operation": func(r *store.IndexResult) error { r.OperationID = "other"; r.Outcomes[0].Err = cause; return nil },
		"count":     func(r *store.IndexResult) error { r.Outcomes = nil; return nil },
		"extra outcome": func(r *store.IndexResult) error {
			r.Outcomes[0].Err = cause
			r.Outcomes = append(r.Outcomes, r.Outcomes[0])
			return nil
		},
		"snapshot": func(r *store.IndexResult) error {
			r.Outcomes[0].Snapshot.Version++
			r.Outcomes[0].Err = cause
			return nil
		},
		"applied with error": func(r *store.IndexResult) error { r.Outcomes[0].Err = cause; return nil },
		"transport":          func(*store.IndexResult) error { return cause },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			indexer := textIndexer(t, func(_ context.Context, batch store.TextBatch) (store.IndexResult, error) {
				result := textApplied(batch)
				err := mutate(&result)
				return result, err
			})
			receipt, err := indexer.Index(context.Background(), textRequest())
			if receipt.State != write.IndexIndeterminate || !errors.Is(err, store.ErrIndexOutcomeUnknown) {
				t.Fatalf("unconfirmed indexing claimed successful: %+v %v", receipt, err)
			}
			if name != "count" && !errors.Is(err, cause) {
				t.Fatalf("lost original error: %v", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	indexer := textIndexer(t, func(_ context.Context, batch store.TextBatch) (store.IndexResult, error) {
		cancel()
		return textApplied(batch), nil
	})
	if receipt, err := indexer.Index(ctx, textRequest()); receipt.State != write.IndexIndeterminate || !errors.Is(err, context.Canceled) || !errors.Is(err, store.ErrIndexOutcomeUnknown) {
		t.Fatalf("lost in-flight cancellation: %+v %v", receipt, err)
	}
}
