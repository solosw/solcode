package store

import (
	"context"
	"errors"

	memory "github.com/solosw/gomemory"
)

var (
	ErrConflict       = errors.New("store: expected version or source precondition conflict")
	ErrOutcomeUnknown = errors.New("store: commit outcome unknown")
)

type CommitStatus string

const (
	CommitApplied  CommitStatus = "applied"
	CommitRejected CommitStatus = "rejected"
	CommitUnknown  CommitStatus = "unknown"
)

// ChangeOutcome corresponds positionally to one input Change. For Applied,
// Memory is the committed snapshot (including tombstone/status changes), with
// version 1 for create or ExpectedVersion+1 otherwise. Rejected has no side
// effect; Unknown means it may have committed and must not be blindly retried.
type ChangeOutcome struct {
	Ref    memory.MemoryRef
	Status CommitStatus
	Memory *memory.Memory
	Err    error
}

type CommitResult struct {
	OperationID string
	Outcomes    []ChangeOutcome
}

// Committer validates the full ChangeSet before I/O, enforces exact partition,
// and returns one outcome per change even on errors. A non-atomic implementation
// may apply only some changes; Err must be non-nil if any change was not Applied.
// Checking target/source versions and writing each accepted record must be one
// atomic operation. If multi-record preconditions cannot be checked safely, the
// implementation rejects the request, rather than emulating CAS with Get+Write.
// OperationID is correlation only; it does not imply durable idempotency.
// Implementations must honor context and ownership rules of Repository.
type Committer interface {
	Commit(context.Context, memory.ChangeSet) (CommitResult, error)
}

// AtomicCommitter is optional. All changes and source preconditions commit as a
// unit in one supported transaction boundary. Unsupported cross-layer/backend
// transactions must be rejected. On uncertain acknowledgement, return Unknown,
// not a claim of rollback. No base Repository must implement this capability.
type AtomicCommitter interface {
	CommitAtomic(context.Context, memory.ChangeSet) (CommitResult, error)
}

// OperationReader is optional durable operation reconciliation, scoped to the
// exact partition. The host defines retention. Querying an unknown OperationID
// returns memory.ErrNotFound, not proof that an in-flight write cannot commit.
type OperationReader interface {
	GetOperation(context.Context, memory.Partition, string) (CommitResult, error)
}

// Eraser handles physical erasure separately from logical ChangeForget.
// ExpectedVersion protects against erasing a concurrently changed record.
// A Complete receipt covers the adapter's declared domain only: derived summaries,
// other indexes, caches and backups must be tracked by the host separately.
type Eraser interface {
	Erase(context.Context, EraseRequest) (EraseResult, error)
}

type EraseRequest struct {
	OperationID string
	Target      memory.VersionedRef
}

type EraseResult struct {
	OperationID string
	Target      memory.VersionedRef
	Complete    bool
}
