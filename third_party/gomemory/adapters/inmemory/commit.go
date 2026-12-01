package inmemory

import (
	"context"
	"errors"
	"fmt"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

var (
	_ store.Committer       = (*Repository)(nil)
	_ store.AtomicCommitter = (*Repository)(nil)
)

// Commit checks all source preconditions against one locked, pre-write snapshot,
// then applies targets independently. A target conflict does not undo other
// targets. Operations are not durably idempotent and no history is retained.
func (r *Repository) Commit(ctx context.Context, set memory.ChangeSet) (store.CommitResult, error) {
	return r.commit(ctx, set, false)
}

// CommitAtomic checks every target and source before applying any changes. The
// transaction boundary is this Repository instance, including its layers.
func (r *Repository) CommitAtomic(ctx context.Context, set memory.ChangeSet) (store.CommitResult, error) {
	return r.commit(ctx, set, true)
}

func (r *Repository) commit(ctx context.Context, set memory.ChangeSet, atomic bool) (store.CommitResult, error) {
	result := store.CommitResult{OperationID: set.OperationID, Outcomes: make([]store.ChangeOutcome, len(set.Changes))}
	for i, change := range set.Changes {
		result.Outcomes[i] = store.ChangeOutcome{Ref: change.Ref, Status: store.CommitRejected}
	}
	rejectAll := func(err error) (store.CommitResult, error) {
		for i := range result.Outcomes {
			result.Outcomes[i].Err = err
		}
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return rejectAll(err)
	}
	if err := set.Validate(); err != nil {
		return rejectAll(err)
	}
	for _, change := range set.Changes {
		if change.ExpectedVersion == ^uint64(0) {
			return rejectAll(fmt.Errorf("%w: record version would overflow", memory.ErrInvalid))
		}
	}
	set = set.Clone()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return rejectAll(err)
	}
	for _, source := range set.Preconditions {
		if err := ctx.Err(); err != nil {
			return rejectAll(err)
		}
		record, exists := r.records[source.Ref]
		if !exists || record.Version != source.Version {
			return rejectAll(fmt.Errorf("%w: source %s", store.ErrConflict, source.Ref.ID))
		}
	}

	staged := make([]memory.Memory, len(set.Changes))
	var failures []error
	now := time.Now().UTC()
	for i, change := range set.Changes {
		err := ctx.Err()
		if err == nil {
			current, exists := r.records[change.Ref]
			if (change.Kind == memory.ChangeCreate && exists) ||
				(change.Kind != memory.ChangeCreate && (!exists || current.Version != change.ExpectedVersion)) {
				err = fmt.Errorf("%w: target %s", store.ErrConflict, change.Ref.ID)
			} else {
				staged[i] = changedRecord(change, current, now)
			}
		}
		if err != nil {
			result.Outcomes[i].Err = err
			failures = append(failures, err)
			continue
		}
		if !atomic {
			if r.records == nil {
				r.records = make(map[memory.MemoryRef]memory.Memory)
			}
			r.records[change.Ref] = staged[i]
			snapshot := staged[i].Clone()
			result.Outcomes[i].Status = store.CommitApplied
			result.Outcomes[i].Memory = &snapshot
		}
	}
	if atomic {
		if len(failures) != 0 {
			return rejectAll(errors.Join(failures...))
		}
		if err := ctx.Err(); err != nil {
			return rejectAll(err)
		}
		if r.records == nil {
			r.records = make(map[memory.MemoryRef]memory.Memory)
		}
		for i, record := range staged {
			r.records[record.Ref] = record
			snapshot := record.Clone()
			result.Outcomes[i].Status = store.CommitApplied
			result.Outcomes[i].Memory = &snapshot
		}
	}
	return result, errors.Join(failures...)
}

func changedRecord(change memory.Change, current memory.Memory, now time.Time) memory.Memory {
	record := current.Clone()
	if change.Draft != nil {
		draft := change.Draft.Clone()
		record = memory.Memory{
			Ref: change.Ref, Kind: draft.Kind, Content: draft.Content, Attributes: draft.Attributes,
			Status: memory.StatusActive, RecordedAt: now,
			ValidFrom: draft.ValidFrom, ValidUntil: draft.ValidUntil, ExpiresAt: draft.ExpiresAt,
			Sources: draft.Sources,
		}
	}
	record.Version = change.ExpectedVersion + 1
	switch change.Kind {
	case memory.ChangeSupersede:
		record.Status = memory.StatusSuperseded
	case memory.ChangeForget:
		record.Status = memory.StatusDeleted
	}
	return record
}
