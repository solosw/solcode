package write

import (
	"context"
	"fmt"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/consolidate"
	"github.com/solosw/gomemory/extract"
)

// Extracting binds a provider-independent extractor to the preparation stage.
// Input source roles remain provenance; no role or source identifier is invented.
func Extracting(extractor extract.Extractor, instructions string) (Preparer, error) {
	if extractor == nil {
		return nil, fmt.Errorf("%w: extractor required", memory.ErrInvalid)
	}
	return PreparerFunc(func(ctx context.Context, req PreparationRequest) (Preparation, error) {
		if err := ctx.Err(); err != nil {
			return Preparation{}, err
		}
		if err := req.Input.Validate(); err != nil {
			return Preparation{}, err
		}
		result, err := extractor.Extract(ctx, extract.Request{
			Partition: memory.Partition{Scope: req.Input.Scope, Layer: req.Input.Layer},
			Messages:  []extract.Message{{Content: req.Input.Content, Sources: req.Input.RememberRequest.Clone().Sources}},
			Existing:  cloneMemories(req.Existing), Instructions: instructions,
		})
		return Preparation{Drafts: result.Drafts}, err
	}), nil
}

// Summarizing binds a summary model to persisted-summary preparation. It does
// not commit. NewProcessor validates that the returned provenance came from the
// input or loaded snapshots, and ChangeSet requires source version preconditions.
// Token limits are passed to the provider; exact final prompt budgeting remains
// the pack.Builder/TokenCounter contract, not a character-count estimate here.
func Summarizing(summarizer consolidate.Summarizer, maxOutputTokens int, instructions string) (Preparer, error) {
	if summarizer == nil || maxOutputTokens <= 0 {
		return nil, fmt.Errorf("%w: summarizer and positive output budget required", memory.ErrInvalid)
	}
	return PreparerFunc(func(ctx context.Context, req PreparationRequest) (Preparation, error) {
		if err := ctx.Err(); err != nil {
			return Preparation{}, err
		}
		if err := req.Input.Validate(); err != nil {
			return Preparation{}, err
		}
		items := []consolidate.SummaryItem{{Content: req.Input.Content, Sources: req.Input.RememberRequest.Clone().Sources}}
		for _, record := range req.Existing {
			ref := record.Ref
			items = append(items, consolidate.SummaryItem{Content: record.Content, Sources: []memory.SourceRef{{Memory: &ref, Version: record.Version}}})
		}
		result, err := summarizer.Summarize(ctx, consolidate.SummaryRequest{
			Partition: memory.Partition{Scope: req.Input.Scope, Layer: req.Input.Layer},
			Items:     items, Instructions: instructions, MaxOutputTokens: maxOutputTokens,
		})
		if err != nil {
			return Preparation{}, err
		}
		draft := memory.Draft{Kind: memory.KindSummary, Content: result.Content, Sources: result.Sources,
			ExpiresAt: req.Input.ExpiresAt}
		return Preparation{Drafts: []memory.Draft{draft.Clone()}}, nil
	}), nil
}
