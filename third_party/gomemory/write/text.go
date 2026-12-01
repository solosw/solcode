package write

import (
	"context"
	"errors"
	"fmt"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

// TextIndexConfig injects a lexical index writer. No model, tokenizer, search
// backend, or combination with vector indexing is selected by this adapter.
type TextIndexConfig struct {
	Writer store.TextWriter
}

type TextIndexer struct{ config TextIndexConfig }

var _ Indexer = (*TextIndexer)(nil)

func NewTextIndexer(config TextIndexConfig) (*TextIndexer, error) {
	if config.Writer == nil {
		return nil, fmt.Errorf("%w: text writer required", memory.ErrInvalid)
	}
	return &TextIndexer{config: config}, nil
}

// Index upserts active committed snapshots and removes deleted/superseded ones.
// Expiry remains an authoritative-read check; it does not schedule index removal.
func (t *TextIndexer) Index(ctx context.Context, req IndexRequest) (receipt IndexReceipt, err error) {
	receipt.State = IndexFailed
	if err := ctx.Err(); err != nil {
		return receipt, err
	}
	batch := store.TextBatch{OperationID: req.OperationID, Partition: req.Partition}
	for _, record := range req.Memories {
		change := store.TextChange{Snapshot: memory.VersionedRef{Ref: record.Ref, Version: record.Version}, Action: store.IndexRemove}
		switch record.Status {
		case memory.StatusActive:
			change.Action, change.Text = store.IndexUpsert, record.Content
		case memory.StatusDeleted, memory.StatusSuperseded:
		default:
			return receipt, fmt.Errorf("%w: unsupported record status", memory.ErrInvalid)
		}
		batch.Changes = append(batch.Changes, change)
	}
	if err := batch.Validate(); err != nil {
		return receipt, err
	}
	if err := ctx.Err(); err != nil {
		return receipt, err
	}
	for _, change := range batch.Changes {
		receipt.Snapshots = append(receipt.Snapshots, change.Snapshot)
	}
	receipt.State = IndexIndeterminate
	detail, applyErr := t.config.Writer.ApplyText(ctx, batch)
	receipt.Details = []store.IndexResult{detail}
	var failures []error
	if applyErr != nil {
		failures = append(failures, applyErr)
	}
	// Retain backend causes even when the acknowledgement itself is malformed.
	for _, outcome := range detail.Outcomes {
		if outcome.Err != nil {
			failures = append(failures, outcome.Err)
		}
	}
	if detail.OperationID != req.OperationID || len(detail.Outcomes) != len(batch.Changes) {
		failures = append(failures, ctx.Err(), store.ErrIndexOutcomeUnknown, fmt.Errorf("%w: text acknowledgement mismatch", memory.ErrInvalid))
		return receipt, errors.Join(failures...)
	}
	receipt.State = IndexSearchable
	for i, outcome := range detail.Outcomes {
		if outcome.Snapshot != batch.Changes[i].Snapshot {
			receipt.State = IndexIndeterminate
			failures = append(failures, fmt.Errorf("%w: text snapshot mismatch", memory.ErrInvalid))
			continue
		}
		if outcome.Status == store.IndexApplied && outcome.Err == nil {
			continue
		}
		if receipt.State != IndexIndeterminate {
			receipt.State = IndexFailed
		}
		var classification error
		switch outcome.Status {
		case store.IndexUnknown:
			receipt.State = IndexIndeterminate
			classification = store.ErrIndexOutcomeUnknown
		case store.IndexRejected:
			classification = store.ErrIndexRejected
		case store.IndexStale:
			classification = store.ErrConflict
		case store.IndexApplied:
			// Applied with an error is a contradictory acknowledgement.
			receipt.State = IndexIndeterminate
			classification = memory.ErrInvalid
		default:
			receipt.State = IndexIndeterminate
			classification = memory.ErrInvalid
		}
		failures = append(failures, fmt.Errorf("text change %s: %s: %w", outcome.Snapshot.Ref.ID, outcome.Status, classification))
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
	if receipt.State == IndexIndeterminate {
		failures = append(failures, store.ErrIndexOutcomeUnknown)
	}
	return receipt, errors.Join(failures...)
}
