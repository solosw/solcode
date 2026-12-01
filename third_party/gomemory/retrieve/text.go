package retrieve

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

// TextConfig connects an independent lexical index, such as BM25, to the
// authoritative record reader. SearchLimit over-fetches before rehydration;
// tokenization, scoring and index maintenance belong to the supplied backend.
type TextConfig struct {
	Index       store.TextSearcher
	Reader      store.Reader
	SearchLimit int
}

// Text preserves the index's best-first order and raw scores. It does not
// embed queries, blend retrieval channels or select a lexical ranking algorithm.
type Text struct{ config TextConfig }

var _ memory.Retriever = (*Text)(nil)

func NewText(config TextConfig) (*Text, error) {
	if config.Index == nil || config.Reader == nil || config.SearchLimit < 0 {
		return nil, fmt.Errorf("%w: text index, reader and non-negative search limit required", memory.ErrInvalid)
	}
	return &Text{config: config}, nil
}

func (t *Text) Retrieve(ctx context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Text) == "" {
		return nil, fmt.Errorf("%w: text query required", memory.ErrInvalid)
	}
	limit := req.Limit
	if limit == 0 {
		limit = memory.DefaultRecallLimit
	}
	partition := memory.Partition{Scope: req.Scope, Layer: req.Layer}
	hits, searchErr := t.config.Index.SearchText(ctx, store.TextQuery{
		Partition: partition, Text: req.Text, Limit: max(limit, t.config.SearchLimit),
	})
	var failures []error
	if searchErr != nil {
		failures = append(failures, searchErr)
	}
	candidates := make([]memory.Candidate, 0)
	seen := make(map[memory.MemoryRef]bool)
	now := time.Now()
	for _, hit := range hits {
		if ctx.Err() != nil {
			break
		}
		if hit.Snapshot.Ref.Partition != partition || hit.Snapshot.Validate() != nil || math.IsNaN(hit.Score) || math.IsInf(hit.Score, 0) {
			failures = append(failures, fmt.Errorf("%w: invalid text indexed hit", memory.ErrInvalid))
			continue
		}
		if seen[hit.Snapshot.Ref] {
			continue
		}
		record, err := t.config.Reader.Get(ctx, hit.Snapshot.Ref)
		if errors.Is(err, memory.ErrNotFound) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		// A newer record cannot substitute for the snapshot used by the index.
		if record.Ref != hit.Snapshot.Ref || record.Version != hit.Snapshot.Version || !record.VisibleAt(now) {
			continue
		}
		seen[record.Ref] = true
		candidates = append(candidates, memory.Candidate{Memory: record.Clone(), Channel: "text",
			RawScore: hit.Score, Explanation: "raw lexical score; authoritative version verified"})
		if len(candidates) == limit {
			break
		}
	}
	// Cancellation can happen during a search with no hits or the last Get.
	if err := ctx.Err(); err != nil {
		failures = append(failures, err)
	}
	return candidates, errors.Join(failures...)
}
