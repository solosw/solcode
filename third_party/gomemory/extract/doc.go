// Package extract defines fact extraction as a read-only processing capability.
//
// Extractors receive messages and existing scoped memories, then produce drafts
// without allocating authoritative IDs, choosing another owner, or writing data.
// Implementations must support concurrent calls, honor context cancellation, not
// mutate inputs, and return caller-owned results. This package provides contracts
// and a function adapter, not a model provider or extraction algorithm.
package extract
