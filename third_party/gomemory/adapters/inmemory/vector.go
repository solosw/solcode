package inmemory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/store"
)

var (
	_ store.VectorSearcher = (*VectorIndex)(nil)
	_ store.VectorWriter   = (*VectorIndex)(nil)
)

type vectorEntry struct {
	version uint64
	action  store.IndexAction
	vector  []float32
}

// VectorIndex is a non-durable exact-search reference index for one immutable
// embedding space. It retains deletion watermarks until the index is discarded.
// Use NewVectorIndex; the zero value is not configured.
// Search takes O(N*dimensions) work within the requested partition and sorts all
// matches. It is intended for examples and small datasets, not large ANN workloads.
type VectorIndex struct {
	space   embedding.Space
	mu      sync.RWMutex
	entries map[memory.MemoryRef]vectorEntry
}

func NewVectorIndex(space embedding.Space) (*VectorIndex, error) {
	if err := space.Validate(); err != nil {
		return nil, err
	}
	return &VectorIndex{space: space, entries: make(map[memory.MemoryRef]vectorEntry)}, nil
}

// ApplyVectors validates the entire batch before any mutation. Valid batches can
// partially succeed on stale versions or conflicting same-version payloads.
func (v *VectorIndex) ApplyVectors(ctx context.Context, batch store.VectorBatch) (store.IndexResult, error) {
	result := store.IndexResult{OperationID: batch.OperationID, Outcomes: make([]store.IndexOutcome, len(batch.Changes))}
	for i, change := range batch.Changes {
		result.Outcomes[i] = store.IndexOutcome{Snapshot: change.Snapshot, Status: store.IndexRejected}
	}
	rejectAll := func(err error) (store.IndexResult, error) {
		for i := range result.Outcomes {
			result.Outcomes[i].Err = err
		}
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return rejectAll(err)
	}
	if err := v.validateBatch(batch); err != nil {
		return rejectAll(err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	var failures []error
	for i, change := range batch.Changes {
		if err := ctx.Err(); err != nil {
			result.Outcomes[i].Err = err
			failures = append(failures, err)
			continue
		}
		previous, exists := v.entries[change.Snapshot.Ref]
		if exists && previous.version > change.Snapshot.Version {
			err := fmt.Errorf("%w: stale index version for %s", store.ErrConflict, change.Snapshot.Ref.ID)
			result.Outcomes[i].Status, result.Outcomes[i].Err = store.IndexStale, err
			failures = append(failures, err)
			continue
		}
		if exists && previous.version == change.Snapshot.Version {
			if previous.action != change.Action || !slices.Equal(previous.vector, change.Vector) {
				err := fmt.Errorf("%w: conflicting payload at the same index version for %s", store.ErrIndexRejected, change.Snapshot.Ref.ID)
				result.Outcomes[i].Err = err
				failures = append(failures, err)
				continue
			}
		} else {
			v.entries[change.Snapshot.Ref] = vectorEntry{
				version: change.Snapshot.Version, action: change.Action,
				vector: append([]float32(nil), change.Vector...),
			}
		}
		result.Outcomes[i].Status = store.IndexApplied
	}
	return result, errors.Join(failures...)
}

// SearchVector returns raw metric scores best-first. Cosine/dot sort descending;
// Euclidean distances sort ascending. Equal scores sort by record ID.
func (v *VectorIndex) SearchVector(ctx context.Context, query store.VectorQuery) (store.VectorResult, error) {
	result := store.VectorResult{Space: v.space}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := query.Partition.Validate(); err != nil {
		return result, err
	}
	if err := v.validateSpace(query.Space); err != nil {
		return result, err
	}
	if query.Limit <= 0 {
		return result, fmt.Errorf("%w: vector search limit must be positive", memory.ErrInvalid)
	}
	if err := validateVector(query.Vector, v.space); err != nil {
		return result, err
	}
	v.mu.RLock()
	for ref, entry := range v.entries {
		if err := ctx.Err(); err != nil {
			v.mu.RUnlock()
			result.Hits = nil // Unsorted partial scans are not a ranked result.
			return result, err
		}
		if ref.Partition == query.Partition && entry.action == store.IndexUpsert {
			result.Hits = append(result.Hits, store.Hit{
				Snapshot: memory.VersionedRef{Ref: ref, Version: entry.version},
				Score:    vectorScore(query.Vector, entry.vector, v.space.Metric),
			})
		}
	}
	v.mu.RUnlock()
	sort.Slice(result.Hits, func(i, j int) bool {
		if result.Hits[i].Score == result.Hits[j].Score {
			return result.Hits[i].Snapshot.Ref.ID < result.Hits[j].Snapshot.Ref.ID
		}
		if v.space.Metric == embedding.MetricEuclidean {
			return result.Hits[i].Score < result.Hits[j].Score
		}
		return result.Hits[i].Score > result.Hits[j].Score
	})
	if len(result.Hits) > query.Limit {
		result.Hits = result.Hits[:query.Limit]
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	return result, nil
}

func (v *VectorIndex) validateSpace(space embedding.Space) error {
	if err := v.space.Validate(); err != nil {
		return err
	}
	if err := space.Validate(); err != nil {
		return err
	}
	if space != v.space {
		return fmt.Errorf("%w: index embedding space mismatch", memory.ErrInvalid)
	}
	return nil
}

func (v *VectorIndex) validateBatch(batch store.VectorBatch) error {
	if err := batch.Partition.Validate(); err != nil {
		return err
	}
	if err := v.validateSpace(batch.Space); err != nil {
		return err
	}
	if strings.TrimSpace(batch.OperationID) == "" || len(batch.Changes) == 0 {
		return fmt.Errorf("%w: index operation ID and changes required", memory.ErrInvalid)
	}
	seen := make(map[memory.MemoryRef]bool, len(batch.Changes))
	for _, change := range batch.Changes {
		if err := change.Snapshot.Validate(); err != nil {
			return err
		}
		if change.Snapshot.Ref.Partition != batch.Partition || seen[change.Snapshot.Ref] {
			return fmt.Errorf("%w: duplicate index target or partition mismatch", memory.ErrInvalid)
		}
		seen[change.Snapshot.Ref] = true
		switch change.Action {
		case store.IndexUpsert:
			if err := validateVector(change.Vector, v.space); err != nil {
				return err
			}
		case store.IndexRemove:
			if len(change.Vector) != 0 {
				return fmt.Errorf("%w: removed index entry cannot contain a vector", memory.ErrInvalid)
			}
		default:
			return fmt.Errorf("%w: unsupported index action", memory.ErrInvalid)
		}
	}
	return nil
}

func validateVector(vector []float32, space embedding.Space) error {
	if len(vector) != space.Dimensions {
		return fmt.Errorf("%w: vector dimensions do not match index space", memory.ErrInvalid)
	}
	var norm float64
	for _, value := range vector {
		x := float64(value)
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Errorf("%w: vector coordinates must be finite", memory.ErrInvalid)
		}
		norm += x * x
	}
	if space.Metric == embedding.MetricCosine && norm == 0 {
		return fmt.Errorf("%w: cosine is undefined for zero vectors", memory.ErrInvalid)
	}
	return nil
}

func vectorScore(a, b []float32, metric embedding.Metric) float64 {
	var dot, normA, normB, distance float64
	for i, x := range a {
		xf, yf := float64(x), float64(b[i])
		dot += xf * yf
		normA += xf * xf
		normB += yf * yf
		difference := xf - yf
		distance += difference * difference
	}
	switch metric {
	case embedding.MetricCosine:
		return dot / (math.Sqrt(normA) * math.Sqrt(normB))
	case embedding.MetricEuclidean:
		return math.Sqrt(distance)
	default:
		return dot
	}
}
