package read

import (
	"context"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/pack"
	"github.com/solosw/gomemory/rank"
)

// RecallSource is satisfied by *memory.Engine. Context processing should use
// Engine.Recall so its final scope/visibility boundary remains in effect.
type RecallSource interface {
	Recall(context.Context, memory.Query) (memory.RecallResult, error)
}

// QueryPreparer is an optional rewrite/expansion capability. Output must retain
// the exact authorized scope and positive effective limit. Text is data, not
// authority to change the scope or instruction role.
type QueryPreparer interface {
	PrepareQuery(context.Context, memory.Query) ([]memory.Query, error)
}

type QueryPreparerFunc func(context.Context, memory.Query) ([]memory.Query, error)

func (f QueryPreparerFunc) PrepareQuery(ctx context.Context, query memory.Query) ([]memory.Query, error) {
	return f(ctx, query)
}

type ContextRequest struct {
	Query     memory.Query
	MaxTokens int
}

type ContextResult struct {
	Recall memory.RecallResult
	Ranked []rank.RankedCandidate
	Bundle pack.Bundle
	// Omissions explains budget, duplicate and unavailable-evidence decisions.
	Omissions []ContextOmission
}

// ContextReader is the optional read-side processing port: authoritative recall
// -> fusion/rerank -> packing/optional summarization. The host supplies the flow
// and policies. Preserve scope, snapshots, errors and source provenance across
// stages. A context summary is transient unless the caller explicitly routes a
// derived draft through an authorized write flow; reads never implicitly write.
// MaxTokens covers the complete bundle with the selected tokenizer/format.
type ContextReader interface {
	ReadContext(context.Context, ContextRequest) (ContextResult, error)
}

type ContextReaderFunc func(context.Context, ContextRequest) (ContextResult, error)

func (f ContextReaderFunc) ReadContext(ctx context.Context, req ContextRequest) (ContextResult, error) {
	return f(ctx, req)
}
