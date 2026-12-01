package write

import (
	"fmt"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

// ValidateFor checks coverage and consistency of an index acknowledgement.
// It cannot independently prove that an external index persisted data.
func (r IndexReceipt) ValidateFor(req IndexRequest) error {
	expected := make(map[memory.VersionedRef]bool, len(req.Memories))
	for _, record := range req.Memories {
		snapshot := memory.VersionedRef{Ref: record.Ref, Version: record.Version}
		if snapshot.Validate() != nil || record.Ref.Partition != req.Partition || expected[snapshot] {
			return fmt.Errorf("%w: invalid index request snapshots", memory.ErrInvalid)
		}
		expected[snapshot] = true
	}
	switch r.State {
	case IndexPending, IndexSearchable, IndexFailed, IndexIndeterminate:
	default:
		return fmt.Errorf("%w: invalid index receipt state", memory.ErrInvalid)
	}
	seen := make(map[memory.VersionedRef]bool, len(r.Snapshots))
	for _, snapshot := range r.Snapshots {
		if !expected[snapshot] || seen[snapshot] {
			return fmt.Errorf("%w: index receipt snapshot mismatch", memory.ErrInvalid)
		}
		seen[snapshot] = true
	}
	if (r.State == IndexPending || r.State == IndexSearchable) && len(seen) != len(expected) {
		return fmt.Errorf("%w: index receipt does not cover every submitted snapshot", memory.ErrInvalid)
	}
	for _, detail := range r.Details {
		if detail.OperationID != req.OperationID || len(detail.Outcomes) != len(expected) {
			return fmt.Errorf("%w: index detail operation or outcome count mismatch", memory.ErrInvalid)
		}
		covered := make(map[memory.VersionedRef]bool, len(detail.Outcomes))
		for _, outcome := range detail.Outcomes {
			if !expected[outcome.Snapshot] || covered[outcome.Snapshot] {
				return fmt.Errorf("%w: index detail snapshot mismatch", memory.ErrInvalid)
			}
			covered[outcome.Snapshot] = true
			switch outcome.Status {
			case store.IndexApplied, store.IndexStale, store.IndexRejected, store.IndexUnknown:
			default:
				return fmt.Errorf("%w: unknown detailed index state", memory.ErrInvalid)
			}
			if r.State == IndexSearchable && (outcome.Status != store.IndexApplied || outcome.Err != nil) {
				return fmt.Errorf("%w: searchable receipt contains unconfirmed indexing", memory.ErrInvalid)
			}
			if r.State == IndexPending && (outcome.Status == store.IndexRejected || outcome.Status == store.IndexUnknown || outcome.Err != nil) {
				return fmt.Errorf("%w: pending receipt contains failed or unknown delivery", memory.ErrInvalid)
			}
		}
	}
	return nil
}
