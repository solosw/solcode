// Package rank defines multi-channel fusion and reranking contracts.
//
// Fusion and reranking operate on supplied candidate snapshots and never fetch
// or create new memory references. Scores are request-local ordering signals,
// not confidence probabilities or values comparable across models or requests.
// Implementations must support concurrent calls, honor context cancellation,
// leave inputs unchanged, and return caller-owned results. No ranking algorithm
// or model provider is implemented by this package.
package rank
