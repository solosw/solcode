package inmemory

import (
	"context"
	"fmt"
	memory "github.com/solosw/gomemory"
)

// Restore initializes an empty repository with authoritative snapshots. It keeps
// versions, status, timestamps and provenance verbatim, unlike Create or Commit.
// Validation and cloning complete before publication; errors leave it unchanged.
// Source existence and scope authorization remain the importing host's job.
func (r *Repository) Restore(ctx context.Context, records []memory.Memory) error {
	next := make(map[memory.MemoryRef]memory.Memory, len(records))
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := record.Ref.Validate(); err != nil {
			return err
		}
		if record.Version == 0 || record.RecordedAt.IsZero() {
			return fmt.Errorf("%w: snapshot version and recorded time required", memory.ErrInvalid)
		}
		switch record.Status {
		case memory.StatusActive, memory.StatusSuperseded, memory.StatusDeleted:
		default:
			return fmt.Errorf("%w: invalid snapshot status", memory.ErrInvalid)
		}
		draft := memory.Draft{Kind: record.Kind, Content: record.Content, Attributes: record.Attributes, ValidFrom: record.ValidFrom, ValidUntil: record.ValidUntil, ExpiresAt: record.ExpiresAt, Sources: record.Sources}
		if err := draft.Validate(); err != nil {
			return err
		}
		for _, ref := range record.Supersedes {
			if err := ref.Validate(); err != nil {
				return err
			}
		}
		if _, ok := next[record.Ref]; ok {
			return fmt.Errorf("%w: duplicate snapshot", memory.ErrInvalid)
		}
		next[record.Ref] = record.Clone()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(r.records) != 0 {
		return fmt.Errorf("%w: restore requires an empty repository", memory.ErrAlreadyExists)
	}
	r.records = next
	return nil
}
