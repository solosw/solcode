package write

import (
	"context"
	"errors"
	"fmt"
	"strings"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/resolve"
	"github.com/solosw/gomemory/store"
)

// ProcessingConfig wires stage capabilities, not providers. Loader and Indexer
// are optional. All implementations are host-owned and concurrent-call safe.
type ProcessingConfig struct {
	Loader    ContextLoader
	Preparer  Preparer
	Resolver  resolve.Resolver
	Committer store.Committer
	Indexer   Indexer
}

type Pipeline struct{ config ProcessingConfig }

var _ Processor = (*Pipeline)(nil)

func NewProcessor(config ProcessingConfig) (*Pipeline, error) {
	if config.Preparer == nil || config.Resolver == nil || config.Committer == nil {
		return nil, fmt.Errorf("%w: preparer, resolver and committer are required", memory.ErrInvalid)
	}
	return &Pipeline{config: config}, nil
}

func (p *Pipeline) Process(ctx context.Context, req ProcessingRequest) (result ProcessingResult, err error) {
	result.Index.State = IndexNotRequested
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if err = req.Input.Validate(); err != nil {
		return result, err
	}
	if strings.TrimSpace(req.OperationID) == "" {
		return result, fmt.Errorf("%w: operation ID required", memory.ErrInvalid)
	}
	input := req.Input
	input.RememberRequest = input.RememberRequest.Clone()
	partition := memory.Partition{Scope: input.Scope, Layer: input.Layer}
	var existing []memory.Memory
	if p.config.Loader != nil {
		loaderInput := input
		loaderInput.RememberRequest = input.RememberRequest.Clone()
		existing, err = p.config.Loader.Load(ctx, loaderInput)
		if err != nil {
			return result, fmt.Errorf("load context: %w", err)
		}
		for _, record := range existing {
			if record.Ref.Partition != partition || record.Ref.Validate() != nil || record.Version == 0 {
				return result, fmt.Errorf("%w: context must contain versioned records in target partition", memory.ErrInvalid)
			}
		}
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	allowedSources := sourceSet(input, existing)
	prepareInput := input
	prepareInput.RememberRequest = input.RememberRequest.Clone()
	result.Prepared, err = p.config.Preparer.Prepare(ctx, PreparationRequest{Input: prepareInput, Existing: cloneMemories(existing)})
	if err != nil {
		return result, fmt.Errorf("prepare: %w", err)
	}
	drafts := make([]memory.Draft, len(result.Prepared.Drafts))
	for i, draft := range result.Prepared.Drafts {
		if err = draft.Validate(); err != nil {
			return result, err
		}
		if err = validateSources(draft, allowedSources); err != nil {
			return result, err
		}
		drafts[i] = draft.Clone()
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	result.Resolved, err = p.config.Resolver.Resolve(ctx, resolve.Request{
		OperationID: req.OperationID, Partition: partition, Drafts: drafts, Existing: cloneMemories(existing),
	})
	if err != nil {
		return result, fmt.Errorf("resolve: %w", err)
	}
	set := result.Resolved.Changes
	if set.OperationID != req.OperationID || set.Partition != partition {
		return result, fmt.Errorf("%w: resolver changed operation ID or target partition", memory.ErrInvalid)
	}
	// An empty proposal is an intentional no-op, not an empty commit success.
	if len(set.Changes) == 0 {
		return result, ctx.Err()
	}
	if err = set.Validate(); err != nil {
		return result, err
	}
	for _, change := range set.Changes {
		if change.Draft != nil {
			if err = validateSources(*change.Draft, allowedSources); err != nil {
				return result, err
			}
		}
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	result.CommitAttempted = true
	result.Commit, err = p.config.Committer.Commit(ctx, set.Clone())
	if receiptErr := result.Commit.ValidateFor(set); receiptErr != nil {
		// With an invalid receipt no claimed snapshot may be indexed or reported
		// as acknowledged. Preserve the original receipt for reconciliation.
		return result, errors.Join(err, store.ErrOutcomeUnknown, receiptErr)
	}
	var committed []memory.Memory
	var failures []error
	if err != nil {
		failures = append(failures, err)
	}
	for _, outcome := range result.Commit.Outcomes {
		switch outcome.Status {
		case store.CommitApplied:
			committed = append(committed, outcome.Memory.Clone())
		case store.CommitUnknown:
			failures = append(failures, errors.Join(store.ErrOutcomeUnknown, outcome.Err))
		case store.CommitRejected:
			failure := outcome.Err
			if failure == nil {
				failure = fmt.Errorf("change %s rejected", outcome.Ref.ID)
			}
			failures = append(failures, failure)
		}
	}
	// Index every acknowledged change, including removals/status changes, even
	// when siblings failed. Unknown outcomes require separate reconciliation.
	if p.config.Indexer != nil && len(committed) > 0 {
		if cancelErr := ctx.Err(); cancelErr != nil {
			result.Index.State = IndexIndeterminate
			failures = append(failures, cancelErr)
		} else {
			indexRequest := IndexRequest{OperationID: req.OperationID, Partition: partition, Memories: committed}
			indexInput := indexRequest
			indexInput.Memories = cloneMemories(committed)
			result.Index, err = p.config.Indexer.Index(ctx, indexInput)
			if receiptErr := result.Index.ValidateFor(indexRequest); receiptErr != nil {
				result.Index.State = IndexIndeterminate
				failures = append(failures, receiptErr)
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("index: %w", err))
			}
			switch result.Index.State {
			case IndexPending, IndexSearchable:
			case IndexFailed, IndexIndeterminate:
				if err == nil {
					failures = append(failures, fmt.Errorf("index state: %s", result.Index.State))
				}
			default:
				failures = append(failures, fmt.Errorf("%w: invalid index receipt state", memory.ErrInvalid))
			}
		}
	}
	if cancelErr := ctx.Err(); cancelErr != nil {
		failures = append(failures, cancelErr)
	}
	return result, errors.Join(failures...)
}

func cloneMemories(records []memory.Memory) []memory.Memory {
	result := make([]memory.Memory, len(records))
	for i, record := range records {
		result[i] = record.Clone()
	}
	return result
}

// ProcessingError retains commit/index acknowledgements when the layer adapter
// returns partial results. Inspect it with errors.As before attempting retries.
type ProcessingError struct {
	Result ProcessingResult
	Err    error
}

func (e *ProcessingError) Error() string { return "process write: " + e.Err.Error() }
func (e *ProcessingError) Unwrap() error { return e.Err }

type OperationIDFunc func(context.Context, memory.WriteRequest) (string, error)

type processingWriter struct {
	processor   Processor
	operationID OperationIDFunc
}

// BindProcessor adapts a layer-local processor to Writer. operationID is supplied
// by trusted host code; correlation IDs alone do not make retries idempotent.
// Call Processor.Process directly for successful index/commit receipts, or inspect
// ProcessingError on failure. No model or store is attached to LayerSpec itself.
func BindProcessor(processor Processor, operationID OperationIDFunc) (memory.Writer, error) {
	if processor == nil || operationID == nil {
		return nil, fmt.Errorf("%w: processor and operation ID function required", memory.ErrInvalid)
	}
	return &processingWriter{processor: processor, operationID: operationID}, nil
}

func (w *processingWriter) Write(ctx context.Context, req memory.WriteRequest) (memory.WriteResult, error) {
	if err := ctx.Err(); err != nil {
		return memory.WriteResult{}, err
	}
	if err := req.Validate(); err != nil {
		return memory.WriteResult{}, err
	}
	copyReq := req
	copyReq.RememberRequest = req.RememberRequest.Clone()
	id, err := w.operationID(ctx, copyReq)
	if err != nil {
		return memory.WriteResult{}, err
	}
	if strings.TrimSpace(id) == "" {
		return memory.WriteResult{}, fmt.Errorf("%w: operation ID required", memory.ErrInvalid)
	}
	copyReq.RememberRequest = req.RememberRequest.Clone()
	result, err := w.processor.Process(ctx, ProcessingRequest{OperationID: id, Input: copyReq})
	var output memory.WriteResult
	if result.CommitAttempted || len(result.Commit.Outcomes) > 0 || result.Commit.OperationID != "" {
		set := result.Resolved.Changes
		if receiptErr := result.Commit.ValidateFor(set); receiptErr != nil || set.OperationID != id ||
			set.Partition != (memory.Partition{Scope: req.Scope, Layer: req.Layer}) {
			return output, &ProcessingError{Result: result, Err: errors.Join(err, store.ErrOutcomeUnknown, receiptErr)}
		}
	}
	// Only accept well-formed acknowledged snapshots in this request partition.
	for _, outcome := range result.Commit.Outcomes {
		if outcome.Status == store.CommitApplied && outcome.Memory != nil && outcome.Memory.Ref == outcome.Ref &&
			outcome.Ref.Partition == (memory.Partition{Scope: req.Scope, Layer: req.Layer}) && outcome.Memory.Version > 0 {
			output.Memories = append(output.Memories, outcome.Memory.Clone())
		}
	}
	if err != nil {
		return output, &ProcessingError{Result: result, Err: err}
	}
	return output, nil
}
