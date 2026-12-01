package consolidate

import (
	"context"

	memory "github.com/solosw/gomemory"
)

// SummaryItem is content plus its attribution snapshot. Sources referencing
// memories must include the exact non-zero input version, not just an ID.
type SummaryItem struct {
	Content string
	Sources []memory.SourceRef
}

// SummaryRequest binds summarization to an authorized processing partition.
// Inputs may originate from different layers within the same authorized Scope;
// their original source layers and versions must not be rewritten to Partition.
// MaxOutputTokens is a positive output budget for the configured model/tokenizer,
// not a guarantee that the whole eventual prompt fits a context window.
type SummaryRequest struct {
	Partition       memory.Partition
	Items           []SummaryItem
	Instructions    string
	MaxOutputTokens int
}

// SummaryResult must retain the supplied source snapshots supporting its content.
// Sources may be a supporting subset but must not invent references or silently
// replace input versions with latest versions. The caller checks provenance and
// token budget before accepting or storing the summary. It must revalidate source
// versions on later reuse and invalidate/rebuild derived summaries as needed.
type SummaryResult struct {
	Content string
	Sources []memory.SourceRef
}

type Summarizer interface {
	Summarize(context.Context, SummaryRequest) (SummaryResult, error)
}

type SummarizerFunc func(context.Context, SummaryRequest) (SummaryResult, error)

func (f SummarizerFunc) Summarize(ctx context.Context, req SummaryRequest) (SummaryResult, error) {
	return f(ctx, req)
}
