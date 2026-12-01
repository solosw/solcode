package write

import (
	"context"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/resolve"
	"github.com/solosw/gomemory/store"
)

// PreparationRequest separates input from previously loaded authoritative
// context. A preparer may wrap extract.Extractor, consolidate.Summarizer or a
// rule-based transformation. It must preserve source versions, not commit.
type PreparationRequest struct {
	Input    memory.WriteRequest
	Existing []memory.Memory
}

type Preparation struct {
	Drafts []memory.Draft
}

type Preparer interface {
	Prepare(context.Context, PreparationRequest) (Preparation, error)
}

type PreparerFunc func(context.Context, PreparationRequest) (Preparation, error)

func (f PreparerFunc) Prepare(ctx context.Context, req PreparationRequest) (Preparation, error) {
	return f(ctx, req)
}

// ContextLoader chooses related context before preparation. No context is loaded
// by default. Implementations cannot silently broaden the request partition.
type ContextLoader interface {
	Load(context.Context, memory.WriteRequest) ([]memory.Memory, error)
}

type ContextLoaderFunc func(context.Context, memory.WriteRequest) ([]memory.Memory, error)

func (f ContextLoaderFunc) Load(ctx context.Context, req memory.WriteRequest) ([]memory.Memory, error) {
	return f(ctx, req)
}

// Indexer maps acknowledged committed snapshots to one or more indexes. It may
// wrap embedding.Embedder + store.VectorWriter. The host chooses sync or durable
// scheduling and must distinguish acceptance from search visibility.
type Indexer interface {
	Index(context.Context, IndexRequest) (IndexReceipt, error)
}

type IndexRequest struct {
	OperationID string
	Partition   memory.Partition
	Memories    []memory.Memory
}

type IndexState string

const (
	IndexNotRequested  IndexState = "not_requested"
	IndexPending       IndexState = "pending"
	IndexSearchable    IndexState = "searchable"
	IndexFailed        IndexState = "failed"
	IndexIndeterminate IndexState = "unknown"
)

type IndexReceipt struct {
	State     IndexState
	Snapshots []memory.VersionedRef
	// Snapshots covers every submitted snapshot for Pending/Searchable.
	// Details identifies index-specific outcomes. Searchable means all requested
	// snapshots are visible to every index selected by this Indexer.
	Details []store.IndexResult
}

// ProcessingRequest carries a host-assigned operation identifier. It is not
// automatically idempotent. Processing is opt-in; Raw Writer is unchanged.
type ProcessingRequest struct {
	OperationID string
	Input       memory.WriteRequest
}

// ProcessingResult preserves stage results independently: commit success is
// not index success. If Err is non-nil, callers still inspect Commit.Outcomes
// before deciding whether any operation is safe to repeat.
type ProcessingResult struct {
	// CommitAttempted distinguishes validation/cancellation before any write from
	// an attempted commit whose acknowledgement may be unknown.
	CommitAttempted bool
	Prepared        Preparation
	Resolved        resolve.Result
	Commit          store.CommitResult
	Index           IndexReceipt
}

// Processor is a layer-local workflow port: Load -> Prepare -> Resolve -> Commit
// -> optional Index. Only validated, authorized changes may reach Committer.
// NewProcessor provides stage sequencing; the host supplies stage implementations
// without a required database or model. Wrap it with BindProcessor to use
// write.To/Route.
type Processor interface {
	Process(context.Context, ProcessingRequest) (ProcessingResult, error)
}

type ProcessorFunc func(context.Context, ProcessingRequest) (ProcessingResult, error)

func (f ProcessorFunc) Process(ctx context.Context, req ProcessingRequest) (ProcessingResult, error) {
	return f(ctx, req)
}
