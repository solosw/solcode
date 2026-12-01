// Package store defines storage interfaces independently of logical layers.
// Applications supply implementations; no database, schema, driver, or deployment
// is required. The inmemory adapter is an optional example, not an engine default.
package store

import (
	"context"

	memory "github.com/solosw/gomemory"
)

// Repository is the minimal append-only authoritative store used by the built-in
// raw writer and scan retriever. Custom layer capabilities may use other storage
// interfaces. The contract specifies behavior, not physical storage technology.
// Create must atomically reject duplicate MemoryRef values, store a defensive
// copy, and return a defensive copy. Get/List return independent snapshots.
// List must enforce exact Scope and Layer, not post-filter a global result set.
// Records remain available here even when expired; retrievers apply visibility.
// Optional mutation, transaction, pagination and index capabilities are separate
// interfaces; implementing Repository does not require implementing them.
type Repository interface {
	Create(context.Context, memory.Memory) (memory.Memory, error)
	Get(context.Context, memory.MemoryRef) (memory.Memory, error)
	List(context.Context, memory.Partition) ([]memory.Memory, error)
}
