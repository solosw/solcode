package retrieve

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/store"
)

// SemanticConfig pins one compatible vector space for this retriever. The same
// space must be used by document indexing; model identity is not inferred from
// dimensions alone. SearchLimit over-fetches candidates before rehydration.
type SemanticConfig struct {
	Embedder    embedding.Embedder
	Space       embedding.Space
	Index       store.VectorSearcher
	Reader      store.Reader
	SearchLimit int
}

type Semantic struct{ config SemanticConfig }

var _ memory.Retriever = (*Semantic)(nil)

func NewSemantic(config SemanticConfig) (*Semantic, error) {
	if config.Embedder == nil || config.Index == nil || config.Reader == nil || config.SearchLimit < 0 {
		return nil, fmt.Errorf("%w: embedder, index, reader and non-negative search limit required", memory.ErrInvalid)
	}
	if err := config.Space.Validate(); err != nil {
		return nil, err
	}
	return &Semantic{config: config}, nil
}

func (s *Semantic) Retrieve(ctx context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Text) == "" {
		return nil, fmt.Errorf("%w: semantic query text required", memory.ErrInvalid)
	}
	input := embedding.Request{Space: s.config.Space, Purpose: embedding.PurposeQuery, Texts: []string{req.Text}}
	vectors, err := s.config.Embedder.Embed(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	if err := vectors.ValidateFor(input); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := req.Limit
	if limit == 0 {
		limit = memory.DefaultRecallLimit
	}
	partition := memory.Partition{Scope: req.Scope, Layer: req.Layer}
	indexed, searchErr := s.config.Index.SearchVector(ctx, store.VectorQuery{
		Partition: partition, Space: input.Space, Vector: append([]float32(nil), vectors.Vectors[0]...), Limit: max(limit, s.config.SearchLimit),
	})
	if indexed.Space != input.Space {
		return nil, errors.Join(searchErr, fmt.Errorf("%w: index returned incompatible vector space", memory.ErrInvalid))
	}
	var failures []error
	if searchErr != nil {
		failures = append(failures, searchErr)
	}
	candidates := make([]memory.Candidate, 0)
	seen := make(map[memory.MemoryRef]bool)
	now := time.Now()
	for _, hit := range indexed.Hits {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		if hit.Snapshot.Ref.Partition != partition || hit.Snapshot.Validate() != nil || math.IsNaN(hit.Score) || math.IsInf(hit.Score, 0) {
			failures = append(failures, fmt.Errorf("%w: invalid indexed hit", memory.ErrInvalid))
			continue
		}
		if seen[hit.Snapshot.Ref] {
			continue
		}
		record, err := s.config.Reader.Get(ctx, hit.Snapshot.Ref)
		if errors.Is(err, memory.ErrNotFound) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		// Version mismatches are stale hits, never substitutes with newer content
		// whose vector did not participate in this search.
		if record.Ref != hit.Snapshot.Ref || record.Version != hit.Snapshot.Version || !record.VisibleAt(now) {
			continue
		}
		seen[record.Ref] = true
		candidates = append(candidates, memory.Candidate{Memory: record.Clone(), Channel: "vector",
			RawScore: hit.Score, Explanation: "raw " + string(input.Space.Metric) + " score; authoritative version verified"})
		if len(candidates) == limit {
			break
		}
	}
	return candidates, errors.Join(failures...)
}
