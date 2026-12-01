package resolve

import (
	"context"

	memory "github.com/solosw/gomemory"
)

// Request contains trusted target identity and untrusted content proposals.
// Existing contains authoritative snapshots in Partition. A resolver chooses
// create/replace/status proposals but cannot expand authorization or write data.
// OperationID must be copied unchanged into Result.Changes.
type Request struct {
	OperationID string
	Partition   memory.Partition
	Drafts      []memory.Draft
	Existing    []memory.Memory
}

// Result may contain no changes if every draft is redundant or rejected.
// Skipped records draft indexes/reasons; it is not a committed deletion.
type Result struct {
	Changes memory.ChangeSet
	Skipped []SkippedDraft
}

type SkippedDraft struct {
	Index  int
	Reason string
}

type Resolver interface {
	Resolve(context.Context, Request) (Result, error)
}

type ResolverFunc func(context.Context, Request) (Result, error)

func (f ResolverFunc) Resolve(ctx context.Context, req Request) (Result, error) {
	return f(ctx, req)
}
