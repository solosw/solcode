package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/store"
)

func (s *Store) validateSpace(space embedding.Space) error {
	if !s.spaceEnabled {
		return fmt.Errorf("%w: vector indexing requires an embedding space", memory.ErrCapability)
	}
	if err := space.Validate(); err != nil {
		return err
	}
	if space != s.space {
		return fmt.Errorf("%w: index embedding space mismatch", memory.ErrInvalid)
	}
	return nil
}

func validateVector(vector []float32, space embedding.Space) error {
	if len(vector) != space.Dimensions {
		return fmt.Errorf("%w: vector dimensions mismatch", memory.ErrInvalid)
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
		return fmt.Errorf("%w: cosine zero vector", memory.ErrInvalid)
	}
	return nil
}

func (s *Store) validateBatch(batch store.VectorBatch) error {
	if err := batch.Partition.Validate(); err != nil {
		return err
	}
	if err := s.validateSpace(batch.Space); err != nil {
		return err
	}
	if strings.TrimSpace(batch.OperationID) == "" || len(batch.Changes) == 0 {
		return fmt.Errorf("%w: index operation and changes required", memory.ErrInvalid)
	}
	seen := make(map[memory.MemoryRef]bool, len(batch.Changes))
	for _, change := range batch.Changes {
		if err := change.Snapshot.Validate(); err != nil {
			return err
		}
		if change.Snapshot.Version > math.MaxInt64 {
			return fmt.Errorf("%w: index version exceeds SQLite signed 64-bit range", memory.ErrInvalid)
		}
		if change.Snapshot.Ref.Partition != batch.Partition || seen[change.Snapshot.Ref] {
			return fmt.Errorf("%w: duplicate index target or partition mismatch", memory.ErrInvalid)
		}
		seen[change.Snapshot.Ref] = true
		switch change.Action {
		case store.IndexUpsert:
			if err := validateVector(change.Vector, s.space); err != nil {
				return err
			}
		case store.IndexRemove:
			if len(change.Vector) != 0 {
				return fmt.Errorf("%w: remove cannot carry a vector", memory.ErrInvalid)
			}
		default:
			return fmt.Errorf("%w: unsupported index action", memory.ErrInvalid)
		}
	}
	return nil
}

// ApplyVectors validates all input before writing. Stale or conflicting entries
// are individually rejected; other valid entries commit together. A remove keeps
// its version watermark, including across Close/Open, so older work cannot revive it.
func (s *Store) ApplyVectors(ctx context.Context, batch store.VectorBatch) (store.IndexResult, error) {
	result := store.IndexResult{OperationID: batch.OperationID, Outcomes: make([]store.IndexOutcome, len(batch.Changes))}
	for i, change := range batch.Changes {
		result.Outcomes[i] = store.IndexOutcome{Snapshot: change.Snapshot, Status: store.IndexRejected}
	}
	fail := func(err error) (store.IndexResult, error) {
		status := store.IndexRejected
		if errors.Is(err, store.ErrIndexOutcomeUnknown) || errors.Is(err, store.ErrOutcomeUnknown) {
			status = store.IndexUnknown
			err = errors.Join(store.ErrIndexOutcomeUnknown, err)
		}
		for i := range result.Outcomes {
			// Version refusals have no side effects, even if other entries in
			// this transaction have an uncertain acknowledgement.
			if result.Outcomes[i].Status == store.IndexStale || result.Outcomes[i].Err != nil {
				continue
			}
			if status == store.IndexUnknown && result.Outcomes[i].Status != store.IndexApplied {
				result.Outcomes[i].Err = err
				continue
			}
			result.Outcomes[i].Status = status
			result.Outcomes[i].Err = err
		}
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if err := s.validateBatch(batch); err != nil {
		return fail(err)
	}
	changes := make([]store.VectorChange, len(batch.Changes))
	for i, change := range batch.Changes {
		changes[i] = change
		changes[i].Vector = append([]float32(nil), change.Vector...)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(fmt.Errorf("sqlite: begin index: %w", err))
	}
	defer tx.Rollback()
	abort := func(err error) (store.IndexResult, error) { return fail(rollbackError(tx, err)) }
	var failures []error
	for i, change := range changes {
		var version int64
		var action string
		var data []byte
		args := append([]any{s.space.ID}, refArgs(change.Snapshot.Ref)...)
		err = tx.QueryRowContext(ctx, "SELECT version,action,vector FROM gm_vectors WHERE space_id=? AND "+refWhere, args...).Scan(&version, &action, &data)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return abort(fmt.Errorf("sqlite: read index version: %w", err))
		}
		if exists && version <= 0 {
			return abort(fmt.Errorf("%w: invalid stored index version", memory.ErrInvalid))
		}
		if exists && uint64(version) > change.Snapshot.Version {
			err := fmt.Errorf("%w: stale index version for %s", store.ErrConflict, change.Snapshot.Ref.ID)
			result.Outcomes[i].Status, result.Outcomes[i].Err = store.IndexStale, err
			failures = append(failures, err)
			continue
		}
		if exists && uint64(version) == change.Snapshot.Version {
			var previous []float32
			if err := json.Unmarshal(data, &previous); err != nil {
				return abort(fmt.Errorf("sqlite: decode index: %w", err))
			}
			if store.IndexAction(action) != change.Action || !slices.Equal(previous, change.Vector) {
				err := fmt.Errorf("%w: conflicting same-version index payload for %s", store.ErrIndexRejected, change.Snapshot.Ref.ID)
				result.Outcomes[i].Err = err
				failures = append(failures, err)
				continue
			}
		} else {
			payload, err := json.Marshal(change.Vector)
			if err != nil {
				return abort(err)
			}
			args = append(args, int64(change.Snapshot.Version), string(change.Action), payload)
			if _, err = tx.ExecContext(ctx, "INSERT INTO gm_vectors(space_id,tenant,namespace,owner_type,owner_id,layer,id,version,action,vector) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(space_id,tenant,namespace,owner_type,owner_id,layer,id) DO UPDATE SET version=excluded.version,action=excluded.action,vector=excluded.vector", args...); err != nil {
				return abort(fmt.Errorf("sqlite: write index: %w", err))
			}
		}
		result.Outcomes[i].Status = store.IndexApplied
	}
	if err := ctx.Err(); err != nil {
		return abort(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(errors.Join(store.ErrIndexOutcomeUnknown, fmt.Errorf("sqlite: index commit: %w", err)))
	}
	return result, errors.Join(failures...)
}

// SearchVector scans persistent vectors in the exact requested partition, then
// sorts by the configured raw metric. It does not implement an ANN index.
func (s *Store) SearchVector(ctx context.Context, query store.VectorQuery) (store.VectorResult, error) {
	result := store.VectorResult{Space: s.space}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := query.Partition.Validate(); err != nil {
		return result, err
	}
	if err := s.validateSpace(query.Space); err != nil {
		return result, err
	}
	if query.Limit <= 0 {
		return result, fmt.Errorf("%w: positive vector limit required", memory.ErrInvalid)
	}
	if err := validateVector(query.Vector, s.space); err != nil {
		return result, err
	}
	args := append([]any{s.space.ID}, partitionArgs(query.Partition)...)
	rows, err := s.db.QueryContext(ctx, "SELECT id,version,vector FROM gm_vectors WHERE space_id=? AND "+partitionWhere+" AND action='upsert'", args...)
	if err != nil {
		return result, fmt.Errorf("sqlite: query vectors: %w", err)
	}
	defer rows.Close()
	hits := make([]store.Hit, 0)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		var id string
		var version int64
		var payload []byte
		if err := rows.Scan(&id, &version, &payload); err != nil {
			return result, fmt.Errorf("sqlite: scan vector: %w", err)
		}
		var vector []float32
		if err := json.Unmarshal(payload, &vector); err != nil {
			return result, fmt.Errorf("sqlite: decode vector: %w", err)
		}
		if version <= 0 {
			return result, fmt.Errorf("%w: invalid persisted vector version", memory.ErrInvalid)
		}
		if err := validateVector(vector, s.space); err != nil {
			return result, fmt.Errorf("sqlite: persisted vector: %w", err)
		}
		score := vectorScore(query.Vector, vector, s.space.Metric)
		hits = append(hits, store.Hit{Snapshot: memory.VersionedRef{Ref: memory.MemoryRef{Partition: query.Partition, ID: id}, Version: uint64(version)}, Score: score})
	}
	if err := rows.Err(); err != nil {
		return result, fmt.Errorf("sqlite: read vectors: %w", err)
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score == hits[j].Score {
			return hits[i].Snapshot.Ref.ID < hits[j].Snapshot.Ref.ID
		}
		if s.space.Metric == embedding.MetricEuclidean {
			return hits[i].Score < hits[j].Score
		}
		return hits[i].Score > hits[j].Score
	})
	if len(hits) > query.Limit {
		hits = hits[:query.Limit]
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.Hits = hits
	return result, nil
}

func vectorScore(a, b []float32, metric embedding.Metric) float64 {
	var dot, normA, normB, distance float64
	for i, x := range a {
		xf, yf := float64(x), float64(b[i])
		dot += xf * yf
		normA += xf * xf
		normB += yf * yf
		delta := xf - yf
		distance += delta * delta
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
