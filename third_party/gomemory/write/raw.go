package write

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

var _ memory.Writer = (*Raw)(nil)

// Raw preserves content without invoking a model. Each call creates a record;
// it does not provide request idempotency or semantic/exact deduplication.
type Raw struct{ repository store.Repository }

func NewRaw(repository store.Repository) (*Raw, error) {
	if repository == nil {
		return nil, fmt.Errorf("%w: repository is required", memory.ErrInvalid)
	}
	return &Raw{repository: repository}, nil
}

func (w *Raw) Write(ctx context.Context, req memory.WriteRequest) (memory.WriteResult, error) {
	if err := ctx.Err(); err != nil {
		return memory.WriteResult{}, err
	}
	if err := req.Validate(); err != nil {
		return memory.WriteResult{}, err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return memory.WriteResult{}, fmt.Errorf("memory ID: %w", err)
	}
	kind := req.Kind
	if kind == "" {
		kind = memory.KindRaw
	}
	record := memory.Memory{
		Ref:        memory.MemoryRef{Partition: memory.Partition{Scope: req.Scope, Layer: req.Layer}, ID: hex.EncodeToString(id[:])},
		Kind:       kind,
		Content:    req.Content,
		Attributes: req.Attributes,
		Version:    1,
		Status:     memory.StatusActive,
		RecordedAt: time.Now().UTC(),
		ExpiresAt:  req.ExpiresAt,
		Sources:    req.Sources,
	}
	saved, err := w.repository.Create(ctx, record.Clone())
	if err != nil {
		return memory.WriteResult{}, fmt.Errorf("write layer %q: %w", req.Layer, err)
	}
	return memory.WriteResult{Memories: []memory.Memory{saved}}, nil
}
