package write

import (
	"context"
	"errors"
	"fmt"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/store"
)

// VectorIndexConfig uses document encoding in the same pinned space as semantic
// query retrieval. No model/provider or physical index is created by the library.
type VectorIndexConfig struct {
	Embedder embedding.Embedder
	Space    embedding.Space
	Writer   store.VectorWriter
}

type VectorIndexer struct{ config VectorIndexConfig }

var _ Indexer = (*VectorIndexer)(nil)

func NewVectorIndexer(config VectorIndexConfig) (*VectorIndexer, error) {
	if config.Embedder == nil || config.Writer == nil {
		return nil, fmt.Errorf("%w: embedder and vector writer required", memory.ErrInvalid)
	}
	if err := config.Space.Validate(); err != nil {
		return nil, err
	}
	return &VectorIndexer{config: config}, nil
}

func (v *VectorIndexer) Index(ctx context.Context, req IndexRequest) (receipt IndexReceipt, err error) {
	receipt.State = IndexIndeterminate
	if err := ctx.Err(); err != nil {
		return receipt, err
	}
	if req.OperationID == "" || len(req.Memories) == 0 {
		return receipt, fmt.Errorf("%w: operation ID and committed snapshots required", memory.ErrInvalid)
	}
	if err := req.Partition.Validate(); err != nil {
		return receipt, err
	}
	batch := store.VectorBatch{OperationID: req.OperationID, Partition: req.Partition, Space: v.config.Space}
	var texts []string
	var positions []int
	seen := make(map[memory.MemoryRef]bool)
	for i, record := range req.Memories {
		snapshot := memory.VersionedRef{Ref: record.Ref, Version: record.Version}
		if err := snapshot.Validate(); err != nil {
			return receipt, err
		}
		if record.Ref.Partition != req.Partition || seen[record.Ref] {
			return receipt, fmt.Errorf("%w: duplicate or foreign index target", memory.ErrInvalid)
		}
		seen[record.Ref] = true
		receipt.Snapshots = append(receipt.Snapshots, snapshot)
		change := store.VectorChange{Snapshot: snapshot, Action: store.IndexRemove}
		switch record.Status {
		case memory.StatusActive:
			change.Action = store.IndexUpsert
			texts = append(texts, record.Content)
			positions = append(positions, i)
		case memory.StatusDeleted, memory.StatusSuperseded:
		default:
			return receipt, fmt.Errorf("%w: unsupported record status", memory.ErrInvalid)
		}
		batch.Changes = append(batch.Changes, change)
	}
	if len(texts) > 0 {
		input := embedding.Request{Space: v.config.Space, Purpose: embedding.PurposeDocument, Texts: texts}
		if err := input.Validate(); err != nil {
			return receipt, err
		}
		vectors, err := v.config.Embedder.Embed(ctx, input)
		if err != nil {
			receipt.State = IndexFailed
			return receipt, err
		}
		if err := vectors.ValidateFor(input); err != nil {
			receipt.State = IndexFailed
			return receipt, err
		}
		for i, position := range positions {
			batch.Changes[position].Vector = append([]float32(nil), vectors.Vectors[i]...)
		}
	}
	if err := ctx.Err(); err != nil {
		return receipt, err
	}
	detail, applyErr := v.config.Writer.ApplyVectors(ctx, batch)
	receipt.Details = []store.IndexResult{detail}
	if detail.OperationID != req.OperationID || len(detail.Outcomes) != len(batch.Changes) {
		return receipt, errors.Join(applyErr, fmt.Errorf("%w: vector acknowledgement mismatch", memory.ErrInvalid))
	}
	var failures []error
	if applyErr != nil {
		failures = append(failures, applyErr)
	}
	receipt.State = IndexSearchable
	for i, outcome := range detail.Outcomes {
		if outcome.Snapshot != batch.Changes[i].Snapshot {
			failures = append(failures, fmt.Errorf("%w: vector snapshot mismatch", memory.ErrInvalid))
			receipt.State = IndexIndeterminate
			continue
		}
		if outcome.Status != store.IndexApplied || outcome.Err != nil {
			if receipt.State != IndexIndeterminate {
				receipt.State = IndexFailed
			}
			if outcome.Status == store.IndexUnknown {
				receipt.State = IndexIndeterminate
			}
			var classification error
			switch outcome.Status {
			case store.IndexUnknown:
				classification = store.ErrIndexOutcomeUnknown
			case store.IndexRejected:
				classification = store.ErrIndexRejected
			case store.IndexStale:
				classification = store.ErrConflict
			case store.IndexApplied:
			default:
				classification = memory.ErrInvalid
			}
			failures = append(failures, fmt.Errorf("vector change %s: %s: %w", outcome.Snapshot.Ref.ID, outcome.Status, errors.Join(outcome.Err, classification)))
		}
	}
	if applyErr != nil && receipt.State == IndexSearchable {
		receipt.State = IndexIndeterminate
	}
	if validationErr := receipt.ValidateFor(req); validationErr != nil {
		receipt.State = IndexIndeterminate
		failures = append(failures, validationErr)
	}
	if ctx.Err() != nil {
		receipt.State = IndexIndeterminate
		failures = append(failures, ctx.Err())
	}
	return receipt, errors.Join(failures...)
}
