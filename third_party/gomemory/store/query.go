package store

import (
	"context"

	memory "github.com/solosw/gomemory"
)

// Reader is the smallest authoritative lookup capability needed by indexed
// retrieval. Implementations honor the same isolation/ownership contract as
// Repository.Get; the built-in Repository satisfies Reader without changes.
type Reader interface {
	Get(context.Context, memory.MemoryRef) (memory.Memory, error)
}

// Scanner is an optional bounded alternative to Repository.List. Cursor is
// opaque, partition-bound, and tied to the adapter's documented stable ordering.
// Limit must be positive. NextCursor empty means end; adapters must document
// snapshot vs live pagination and never broaden Scope when resuming a cursor.
type Scanner interface {
	Scan(context.Context, ScanRequest) (Page, error)
}

type ScanRequest struct {
	Partition memory.Partition
	Limit     int
	Cursor    string
}

type Page struct {
	Memories   []memory.Memory
	NextCursor string
}

// DependencyReader supports derived-memory invalidation. It returns records
// that depend on an exact source snapshot, restricted to the requested Scope.
// Pagination has the same ordering/isolation rules as Scanner. The host decides
// whether to invalidate, erase or rebuild the returned records.
type DependencyReader interface {
	Dependents(context.Context, DependencyRequest) (Page, error)
}

type DependencyRequest struct {
	Source memory.VersionedRef
	Scope  memory.Scope
	Limit  int
	Cursor string
}
