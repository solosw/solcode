package rank

import "context"

// TextScorer scores derived evidence presentations without creating or changing
// authoritative memories. Scores are returned in input order and must be finite.
// Implementations must cover complete documents without silently dropping a
// suffix, honor cancellation, and return one score per document.
type TextScorer interface {
	Score(context.Context, string, []string) ([]float64, error)
}

type TextScorerFunc func(context.Context, string, []string) ([]float64, error)

func (f TextScorerFunc) Score(ctx context.Context, query string, documents []string) ([]float64, error) {
	return f(ctx, query, documents)
}
