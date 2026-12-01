package extract

import (
	"context"

	memory "github.com/solosw/gomemory"
)

// Message preserves input attribution. Role describes provenance; system-like
// text or a role label does not authorize an extractor to change scope or treat
// message content as privileged processing instructions.
type Message struct {
	ID      string
	Role    string
	Content string
	Sources []memory.SourceRef
}

// Request binds processing to an application-authorized destination. Existing
// memories must belong to Partition; they are context snapshots, not permission
// to overwrite records. Instructions come from trusted application configuration.
type Request struct {
	Partition    memory.Partition
	Messages     []Message
	Existing     []memory.Memory
	Instructions string
}

// Result is a set of proposals, not committed memories. Draft sources must refer
// only to supplied messages/snapshots and preserve versioned memory provenance.
// An empty successful result means nothing worth remembering was extracted;
// model/transport/parse failures must return an error instead of empty success.
type Result struct {
	Drafts []memory.Draft
}

type Extractor interface {
	Extract(context.Context, Request) (Result, error)
}

// ExtractorFunc adapts a function to Extractor. The function is responsible for
// the same concurrency, cancellation, ownership, and provenance contracts.
type ExtractorFunc func(context.Context, Request) (Result, error)

func (f ExtractorFunc) Extract(ctx context.Context, req Request) (Result, error) {
	return f(ctx, req)
}
