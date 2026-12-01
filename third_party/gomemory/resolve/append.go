package resolve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"

	memory "github.com/solosw/gomemory"
)

// Append creates a new record for every draft. It makes no claim of semantic
// deduplication, conflict resolution or durable retry idempotency. IDs are
// assigned locally, never accepted from model output.
func Append() Resolver {
	return ResolverFunc(func(ctx context.Context, req Request) (Result, error) {
		result := Result{Changes: memory.ChangeSet{OperationID: req.OperationID, Partition: req.Partition}}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if err := req.Partition.Validate(); err != nil {
			return result, err
		}
		if strings.TrimSpace(req.OperationID) == "" {
			return result, fmt.Errorf("%w: operation ID required", memory.ErrInvalid)
		}
		versions := make(map[memory.MemoryRef]uint64)
		for _, original := range req.Drafts {
			if err := ctx.Err(); err != nil {
				return Result{}, err
			}
			draft := original.Clone()
			if err := draft.Validate(); err != nil {
				return Result{}, err
			}
			for _, source := range draft.Sources {
				if source.Memory == nil {
					continue
				}
				ref := *source.Memory
				if ref.Partition.Scope != req.Partition.Scope {
					return Result{}, fmt.Errorf("%w: source scope mismatch", memory.ErrInvalid)
				}
				if version, ok := versions[ref]; ok {
					if version != source.Version {
						return Result{}, fmt.Errorf("%w: inconsistent source versions", memory.ErrInvalid)
					}
				} else {
					versions[ref] = source.Version
					result.Changes.Preconditions = append(result.Changes.Preconditions, memory.VersionedRef{Ref: ref, Version: source.Version})
				}
			}
			var bytes [16]byte
			if _, err := rand.Read(bytes[:]); err != nil {
				return Result{}, err
			}
			result.Changes.Changes = append(result.Changes.Changes, memory.Change{Kind: memory.ChangeCreate, Ref: memory.MemoryRef{Partition: req.Partition, ID: hex.EncodeToString(bytes[:])}, Draft: &draft})
		}
		if len(result.Changes.Changes) > 0 {
			if err := result.Changes.Validate(); err != nil {
				return Result{}, err
			}
		}
		return result, nil
	})
}
