package store

import (
	"context"
	"errors"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
)

var (
	ErrIndexOutcomeUnknown = errors.New("store: index outcome unknown")
	ErrIndexRejected       = errors.New("store: index change rejected")
)

// Hit identifies a versioned authoritative record; index payload is never the
// authority. Rehydrate and require an exact version match before returning it.
// Score is raw backend similarity/distance; vector space Metric defines its
// direction. Results are already best-first; scores across channels cannot be added.
type Hit struct {
	Snapshot memory.VersionedRef
	Score    float64
}

type VectorQuery struct {
	Partition memory.Partition
	Space     embedding.Space
	Vector    []float32
	Limit     int
}

type VectorResult struct {
	Space embedding.Space
	Hits  []Hit
}

// VectorSearcher enforces exact partition/space and positive Limit. Unknown
// spaces must return an error, not search a different model silently. The host
// supplies all index implementations. Partial results may accompany an error.
type VectorSearcher interface {
	SearchVector(context.Context, VectorQuery) (VectorResult, error)
}

type IndexAction string

const (
	IndexUpsert IndexAction = "upsert"
	IndexRemove IndexAction = "remove"
)

type VectorChange struct {
	Snapshot memory.VersionedRef
	Action   IndexAction
	// Vector is required for upsert and absent for remove.
	Vector []float32
}

type VectorBatch struct {
	OperationID string
	Partition   memory.Partition
	Space       embedding.Space
	Changes     []VectorChange
}

type IndexStatus string

const (
	IndexApplied  IndexStatus = "applied"
	IndexStale    IndexStatus = "stale"
	IndexRejected IndexStatus = "rejected"
	IndexUnknown  IndexStatus = "unknown"
)

type IndexOutcome struct {
	Snapshot memory.VersionedRef
	Status   IndexStatus
	Err      error
}

type IndexResult struct {
	OperationID string
	Outcomes    []IndexOutcome
}

// VectorWriter applies version-monotonic updates within partition+space. Older
// writes cannot resurrect removed records. Replays of the same version/action
// are idempotent; a conflicting payload at the same version must be rejected.
// Remove retains a version watermark. Outcomes align with input order even on
// partial failure; acknowledgement means visible to SearchVector on this index.
// This capability does not make Repository+index writes one atomic transaction.
type VectorWriter interface {
	ApplyVectors(context.Context, VectorBatch) (IndexResult, error)
}

// TextSearcher is independent of VectorSearcher: lexical recall (for example
// BM25) can add new candidates instead of merely boosting vector candidates.
// The implementation owns tokenization, ranking configuration and corpus
// statistics; TextQuery does not select an algorithm. Return best-first hits
// with finite raw scores and exact indexed versions. Partial results may
// accompany an error. Enforce exact Partition and at most positive Limit.
// Index payloads never replace authoritative Reader.Get checks.
type TextSearcher interface {
	SearchText(context.Context, TextQuery) ([]Hit, error)
}

type TextQuery struct {
	Partition memory.Partition
	Text      string
	Limit     int
}
