// Package inmemory provides a concurrency-safe, non-durable reference adapter.
package inmemory

import (
	"context"
	"fmt"
	"sort"
	"sync"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

var _ store.Repository = (*Repository)(nil)

// Repository has a usable zero value. No process-global data is used.
type Repository struct {
	mu      sync.RWMutex
	records map[memory.MemoryRef]memory.Memory
}

func New() *Repository { return &Repository{} }

func (r *Repository) Create(ctx context.Context, record memory.Memory) (memory.Memory, error) {
	if err := ctx.Err(); err != nil {
		return memory.Memory{}, err
	}
	if err := record.Ref.Validate(); err != nil {
		return memory.Memory{}, err
	}
	if record.Version != 1 || record.Status != memory.StatusActive {
		return memory.Memory{}, fmt.Errorf("%w: new records require version 1 and active status", memory.ErrInvalid)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return memory.Memory{}, err
	}
	if _, exists := r.records[record.Ref]; exists {
		return memory.Memory{}, fmt.Errorf("%w: %s", memory.ErrAlreadyExists, record.Ref.ID)
	}
	if r.records == nil {
		r.records = make(map[memory.MemoryRef]memory.Memory)
	}
	r.records[record.Ref] = record.Clone()
	return record.Clone(), nil
}

func (r *Repository) Get(ctx context.Context, ref memory.MemoryRef) (memory.Memory, error) {
	if err := ctx.Err(); err != nil {
		return memory.Memory{}, err
	}
	if err := ref.Validate(); err != nil {
		return memory.Memory{}, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return memory.Memory{}, err
	}
	record, exists := r.records[ref]
	if !exists {
		return memory.Memory{}, fmt.Errorf("%w: %s", memory.ErrNotFound, ref.ID)
	}
	return record.Clone(), nil
}

func (r *Repository) List(ctx context.Context, partition memory.Partition) ([]memory.Memory, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := partition.Validate(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	records := make([]memory.Memory, 0)
	for ref, record := range r.records {
		if err := ctx.Err(); err != nil {
			r.mu.RUnlock()
			return nil, err
		}
		if ref.Partition == partition {
			records = append(records, record.Clone())
		}
	}
	r.mu.RUnlock()
	sort.Slice(records, func(i, j int) bool {
		if records[i].RecordedAt.Equal(records[j].RecordedAt) {
			return records[i].Ref.ID < records[j].Ref.ID
		}
		return records[i].RecordedAt.After(records[j].RecordedAt)
	})
	return records, nil
}
