// Package consolidate defines summarization with explicit provenance.
//
// The same Summarizer may produce stored memory summaries or compress retrieved
// context. The caller chooses whether and where to persist the result; a
// Summarizer never commits records or starts background consolidation jobs.
// Implementations must support concurrent calls, honor context cancellation,
// leave inputs unchanged, and return caller-owned results.
package consolidate
