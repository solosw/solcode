package memory

import (
	"fmt"
	"strings"
)

type ChangeKind string

const (
	ChangeCreate    ChangeKind = "create"
	ChangeReplace   ChangeKind = "replace"
	ChangeSupersede ChangeKind = "supersede"
	// ChangeForget is logical deletion. Physical erasure and derived-data cleanup
	// require the separate store.Eraser capability and a completion receipt.
	ChangeForget ChangeKind = "forget"
)

// Change is a proposal, not proof of a successful write. IDs are assigned by
// trusted application code, not taken from arbitrary model output.
// Creates require ExpectedVersion=0 and absence; other kinds require exact CAS.
// Replace creates the next version with Draft; Supersede/Forget retain no Draft.
type Change struct {
	Ref             MemoryRef
	Kind            ChangeKind
	ExpectedVersion uint64
	Draft           *Draft
}

// ChangeSet is restricted to one partition. Preconditions verify dependencies
// (e.g. summary source versions), independently of target mutations. By default
// sources must belong to the same Scope; cross-scope derivation requires a host
// policy and is not covered by this contract.
type ChangeSet struct {
	OperationID   string
	Partition     Partition
	Changes       []Change
	Preconditions []VersionedRef
}

func (s ChangeSet) Validate() error {
	if err := s.Partition.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(s.OperationID) == "" || len(s.Changes) == 0 {
		return fmt.Errorf("%w: operation ID and changes are required", ErrInvalid)
	}
	dependencies := make(map[MemoryRef]uint64, len(s.Preconditions))
	for _, dep := range s.Preconditions {
		if err := dep.Validate(); err != nil {
			return err
		}
		if dep.Ref.Partition.Scope != s.Partition.Scope {
			return fmt.Errorf("%w: dependency scope mismatch", ErrInvalid)
		}
		if version, ok := dependencies[dep.Ref]; ok && version != dep.Version {
			return fmt.Errorf("%w: inconsistent source versions", ErrInvalid)
		}
		dependencies[dep.Ref] = dep.Version
	}
	seen := make(map[MemoryRef]bool, len(s.Changes))
	for _, change := range s.Changes {
		if err := change.Ref.Validate(); err != nil {
			return err
		}
		if change.Ref.Partition != s.Partition || seen[change.Ref] {
			return fmt.Errorf("%w: duplicate target or partition mismatch", ErrInvalid)
		}
		seen[change.Ref] = true
		switch change.Kind {
		case ChangeCreate:
			if change.ExpectedVersion != 0 || change.Draft == nil {
				return fmt.Errorf("%w: create requires absence and a draft", ErrInvalid)
			}
		case ChangeReplace:
			if change.ExpectedVersion == 0 || change.Draft == nil {
				return fmt.Errorf("%w: replace requires a version and a draft", ErrInvalid)
			}
		case ChangeSupersede, ChangeForget:
			if change.ExpectedVersion == 0 || change.Draft != nil {
				return fmt.Errorf("%w: status change requires a version and no draft", ErrInvalid)
			}
		default:
			return fmt.Errorf("%w: unknown change kind %q", ErrInvalid, change.Kind)
		}
		if version, ok := dependencies[change.Ref]; ok && version != change.ExpectedVersion {
			return fmt.Errorf("%w: target and dependency versions disagree", ErrInvalid)
		}
		if change.Draft != nil {
			if err := change.Draft.Validate(); err != nil {
				return err
			}
			for _, source := range change.Draft.Sources {
				if source.Memory == nil {
					continue
				}
				if source.Memory.Partition.Scope != s.Partition.Scope {
					return fmt.Errorf("%w: source scope mismatch", ErrInvalid)
				}
				if dependencies[*source.Memory] != source.Version {
					return fmt.Errorf("%w: memory sources require version preconditions", ErrInvalid)
				}
			}
		}
	}
	return nil
}

func (s ChangeSet) Clone() ChangeSet {
	copySet := s
	copySet.Preconditions = append([]VersionedRef(nil), s.Preconditions...)
	copySet.Changes = make([]Change, len(s.Changes))
	for i, change := range s.Changes {
		copySet.Changes[i] = change
		if change.Draft != nil {
			draft := change.Draft.Clone()
			copySet.Changes[i].Draft = &draft
		}
	}
	return copySet
}
