// Package pack defines token counting and structured context assembly contracts.
//
// Builders select or summarize caller-authorized memory snapshots without
// persisting results or elevating memory content into system instructions.
// Implementations must support concurrent calls, honor context cancellation,
// leave inputs unchanged, and return caller-owned results. No tokenizer,
// prompt renderer, summarization algorithm, or model provider is supplied here.
package pack
