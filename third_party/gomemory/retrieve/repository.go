// Package retrieve provides layer retrievers independently of recall plans.
package retrieve

import (
	"context"
	"fmt"
	"strings"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

var _ memory.Retriever = (*Repository)(nil)

// Repository performs a case-insensitive substring scan, newest first.
// It is a reference implementation, not semantic search, BM25 or a ranker.
// An empty query returns the most recent visible records.
type Repository struct{ repository store.Repository }

func NewRepository(repository store.Repository) (*Repository, error) {
	if repository == nil {
		return nil, fmt.Errorf("%w: repository is required", memory.ErrInvalid)
	}
	return &Repository{repository: repository}, nil
}

func (r *Repository) Retrieve(ctx context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	partition := memory.Partition{Scope: req.Scope, Layer: req.Layer}
	records, err := r.repository.List(ctx, partition)
	if err != nil {
		return nil, err
	}
	// Do not depend on adapter ordering.
	sortRecords(records)
	limit := req.Limit
	if limit == 0 {
		limit = memory.DefaultRecallLimit
	}
	now := time.Now()
	text := strings.ToLower(strings.TrimSpace(req.Text))
	candidates := make([]memory.Candidate, 0)
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if record.Ref.Partition != partition || !record.VisibleAt(now) {
			continue
		}
		if text != "" && !strings.Contains(strings.ToLower(record.Content), text) {
			continue
		}
		candidates = append(candidates, memory.Candidate{
			Memory: record.Clone(), Channel: "substring", RawScore: 1,
			Explanation: "exact-scope substring match; newest first; score is not relevance probability",
		})
		if len(candidates) == limit {
			break
		}
	}
	return candidates, nil
}
