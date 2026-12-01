package store

import (
	"fmt"

	memory "github.com/solosw/gomemory"
)

// ValidateFor checks acknowledgement structure, never proves durability by itself.
func (r CommitResult) ValidateFor(set memory.ChangeSet) error {
	if err := set.Validate(); err != nil {
		return err
	}
	if r.OperationID != set.OperationID || len(r.Outcomes) != len(set.Changes) {
		return fmt.Errorf("%w: commit receipt does not align with request", memory.ErrInvalid)
	}
	for i, outcome := range r.Outcomes {
		change := set.Changes[i]
		if outcome.Ref != change.Ref {
			return fmt.Errorf("%w: commit target mismatch", memory.ErrInvalid)
		}
		switch outcome.Status {
		case CommitApplied:
			if outcome.Memory == nil || outcome.Err != nil {
				return fmt.Errorf("%w: applied outcome needs a snapshot and no error", memory.ErrInvalid)
			}
			record := outcome.Memory
			if record.Ref != change.Ref || record.Version == 0 || record.Version-1 != change.ExpectedVersion {
				return fmt.Errorf("%w: committed snapshot version mismatch", memory.ErrInvalid)
			}
			expectedStatus := memory.StatusActive
			if change.Kind == memory.ChangeForget {
				expectedStatus = memory.StatusDeleted
			}
			if change.Kind == memory.ChangeSupersede {
				expectedStatus = memory.StatusSuperseded
			}
			if record.Status != expectedStatus {
				return fmt.Errorf("%w: committed status mismatch", memory.ErrInvalid)
			}
		case CommitRejected, CommitUnknown:
			if outcome.Memory != nil {
				return fmt.Errorf("%w: unconfirmed outcome cannot claim a snapshot", memory.ErrInvalid)
			}
		default:
			return fmt.Errorf("%w: unknown commit status", memory.ErrInvalid)
		}
	}
	return nil
}
