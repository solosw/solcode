// Package embedding defines provider-independent text embedding contracts.
//
// An Embedder can serve document writes and query reads. Its implementation must
// be safe for concurrent calls, honor context cancellation, and leave requests
// unchanged. Returned slices belong to the caller and must not be mutated after
// return. No model client, inference algorithm, or database is supplied here.
package embedding
