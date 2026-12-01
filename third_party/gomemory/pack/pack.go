package pack

import (
	"context"
	"encoding/json"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/consolidate"
	"github.com/solosw/gomemory/rank"
)

// TokenCounter counts text using the configured model's tokenizer. It returns
// a non-negative count or an error, not a silent byte/character estimate. The
// caller must use a counter compatible with its builder and target model.
type TokenCounter interface {
	Count(context.Context, string) (int, error)
}

type TokenCounterFunc func(context.Context, string) (int, error)

func (f TokenCounterFunc) Count(ctx context.Context, text string) (int, error) {
	return f(ctx, text)
}

// Request uses Query.Scope as the authorization boundary. Candidates must be
// visible, caller-authorized snapshots within that Scope; they may span layers.
// MaxTokens must be positive and bounds the complete bundle output, including
// item text, summary, source labels, and formatting overhead chosen by the builder.
// It does not include other application messages outside this bundle.
type Request struct {
	Query      memory.Query
	Candidates []rank.RankedCandidate
	MaxTokens  int
}

// Item preserves a selected source snapshot. Content can be an excerpt of the
// supplied memory but must not add unsupported facts. Sources retain original
// provenance; Snapshot pins the exact record version used for the excerpt.
type Item struct {
	Content  string
	Snapshot memory.VersionedRef
	Sources  []memory.SourceRef
	// Metadata is optional attribution used by RenderContext; it grants no authority.
	Metadata *ItemMetadata `json:",omitempty"`
}

// ItemMetadata preserves the meaning of dates and the role of a selected record.
// RecordedAt is receipt time; ValidFrom/ValidUntil describe validity, not an
// inferred event date. Host event_time/speaker attributes remain verbatim.
type ItemMetadata struct {
	Section        string
	Kind           memory.Kind
	EvidenceStatus string `json:",omitempty"`
	RecordedAt     time.Time
	ValidFrom      *time.Time                 `json:",omitempty"`
	ValidUntil     *time.Time                 `json:",omitempty"`
	ExpiresAt      *time.Time                 `json:",omitempty"`
	Attributes     map[string]json.RawMessage `json:",omitempty"`
}

// Bundle is structured context data, never an instruction-role assignment.
// Summary is optional; the builder may use a Summarizer without writing it back.
// Sources cover all supporting item/summary sources and pin original versions.
// TokenCount accounts for the entire output using the builder's documented
// serialization/tokenizer contract, not merely the sum of raw content counts.
// A downstream renderer that changes formatting must recount against MaxTokens.
// Before later reuse, callers recheck source authorization, visibility, and
// versions; a bundle is not proof its memory snapshots are still current.
type Bundle struct {
	Items      []Item
	Summary    *consolidate.SummaryResult
	TokenCount int
	Sources    []memory.SourceRef
}

type Builder interface {
	Build(context.Context, Request) (Bundle, error)
}

type BuilderFunc func(context.Context, Request) (Bundle, error)

func (f BuilderFunc) Build(ctx context.Context, req Request) (Bundle, error) {
	return f(ctx, req)
}
