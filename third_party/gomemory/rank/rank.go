package rank

import (
	"context"

	memory "github.com/solosw/gomemory"
)

// Channel names a recall path. Its input order is best-first according to that
// path's own metric; distance channels must order smaller distances first.
// Raw scores retain their native meanings and must not be blindly added across
// channels. Duplicate references across channels are expected.
type Channel struct {
	Name       string
	Candidates []memory.Candidate
}

// FusionRequest contains uniquely named channels from the authorized Scope.
// Limit must be positive. Candidates must already have passed visibility and
// authoritative-version checks; fusion does not replace those checks.
type FusionRequest struct {
	Scope    memory.Scope
	Channels []Channel
	Limit    int
}

// RankedCandidate preserves the exact supplied memory snapshot and records a
// finite, higher-is-better ordering score valid only within this result set.
type RankedCandidate struct {
	Candidate memory.Candidate
	Score     float64
}

// FusionResult is best-first and contains at most Limit distinct MemoryRef
// values. Each selected candidate must be a supplied snapshot, including version
// and content; fusion must not manufacture references or merge incompatible
// versions of a record. Callers must resolve version conflicts before fusion.
type FusionResult struct {
	Candidates []RankedCandidate
}

type Fuser interface {
	Fuse(context.Context, FusionRequest) (FusionResult, error)
}

type FuserFunc func(context.Context, FusionRequest) (FusionResult, error)

func (f FuserFunc) Fuse(ctx context.Context, req FusionRequest) (FusionResult, error) {
	return f(ctx, req)
}

// RerankRequest uses Query.Scope as its ownership boundary. Limit must be
// positive. Query.Limit remains the application's recall limit; this stage's
// Limit controls how many of the supplied candidates may be returned.
type RerankRequest struct {
	Query      memory.Query
	Candidates []memory.Candidate
	Limit      int
}

// RerankResult is best-first with distinct supplied references, at most Limit
// entries. Candidate content, provenance, and version must remain unchanged;
// only ordering and request-local scores are produced by the reranker.
type RerankResult struct {
	Candidates []RankedCandidate
}

type Reranker interface {
	Rerank(context.Context, RerankRequest) (RerankResult, error)
}

type RerankerFunc func(context.Context, RerankRequest) (RerankResult, error)

func (f RerankerFunc) Rerank(ctx context.Context, req RerankRequest) (RerankResult, error) {
	return f(ctx, req)
}
