package read

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/pack"
	"github.com/solosw/gomemory/rank"
	"github.com/solosw/gomemory/store"
)

// ContextInput binds an existing recall source to one explicitly authorized
// partition. Inputs are tried in configuration order; scores from different
// layers are never added. Recent clears the search text but not the scope.
type ContextInput struct {
	Name            string
	Scope           memory.Scope
	Layer           string
	Source          RecallSource
	Limit           int
	MaxTokens       int
	Recent          bool
	Select          func(memory.Query) bool
	RequireEvidence bool
}

// LayeredContextConfig is host-owned authorization/configuration, not model
// output. Scope is the exact request identity; input scopes and evidence
// partitions grant explicit additional access for this reader instance. Create
// a reader per authorized user/session/agent binding; do not reuse it for others.
type LayeredContextConfig struct {
	Scope              memory.Scope
	Inputs             []ContextInput
	Counter            pack.TokenCounter
	Reader             store.Reader
	EvidencePartitions []memory.Partition
	// ResolveSources maps external source IDs to exact snapshots. The adapter
	// verifies that each returned record actually carries the cited ID and role.
	// Only roots requiring evidence use this callback; no recursive expansion.
	ResolveSources func(context.Context, memory.Memory) ([]memory.VersionedRef, error)
	EvidenceLimit  int
}

// ContextOmission explains selection decisions without adding them to model
// content. Budget omissions are not backend failures; errors remain inspectable.
type ContextOmission struct {
	Snapshot memory.VersionedRef
	Section  string
	Reason   string
}

// LayeredContext implements the existing ContextReader. It performs no writes,
// invents no facts, and never promotes stored text to system instructions.
type LayeredContext struct{ config LayeredContextConfig }

var _ ContextReader = (*LayeredContext)(nil)

func NewLayeredContext(config LayeredContextConfig) (*LayeredContext, error) {
	if err := config.Scope.Validate(); err != nil {
		return nil, err
	}
	if config.Counter == nil || len(config.Inputs) == 0 || config.EvidenceLimit < 0 {
		return nil, fmt.Errorf("%w: inputs, tokenizer and non-negative evidence limit required", memory.ErrInvalid)
	}
	if config.EvidenceLimit == 0 {
		config.EvidenceLimit = 8
	}
	config.Inputs = append([]ContextInput(nil), config.Inputs...)
	config.EvidencePartitions = append([]memory.Partition(nil), config.EvidencePartitions...)
	seen := map[string]bool{}
	for i := range config.Inputs {
		input := &config.Inputs[i]
		if input.Scope == (memory.Scope{}) {
			input.Scope = config.Scope
		}
		if err := (memory.Partition{Scope: input.Scope, Layer: input.Layer}).Validate(); err != nil {
			return nil, err
		}
		if strings.TrimSpace(input.Name) == "" || seen[input.Name] || input.Source == nil || input.Limit < 0 || input.MaxTokens < 0 {
			return nil, fmt.Errorf("%w: unique named sources and non-negative limits required", memory.ErrInvalid)
		}
		seen[input.Name] = true
		if input.Limit == 0 {
			input.Limit = memory.DefaultRecallLimit
		}
		if input.RequireEvidence && (config.Reader == nil || len(config.EvidencePartitions) == 0) {
			return nil, fmt.Errorf("%w: evidence reader and explicit partitions required", memory.ErrInvalid)
		}
	}
	for _, p := range config.EvidencePartitions {
		if err := p.Validate(); err != nil {
			return nil, err
		}
	}
	return &LayeredContext{config: config}, nil
}

func snapshotOf(record memory.Memory) memory.VersionedRef {
	return memory.VersionedRef{Ref: record.Ref, Version: record.Version}
}
func contextItem(record memory.Memory, section, status string) pack.Item {
	record = record.Clone()
	return pack.Item{Content: record.Content, Snapshot: snapshotOf(record), Sources: record.Sources, Metadata: &pack.ItemMetadata{Section: section, Kind: record.Kind, EvidenceStatus: status, RecordedAt: record.RecordedAt, ValidFrom: record.ValidFrom, ValidUntil: record.ValidUntil, ExpiresAt: record.ExpiresAt, Attributes: record.Attributes}}
}

func (r *LayeredContext) ReadContext(ctx context.Context, req ContextRequest) (result ContextResult, err error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := req.Query.Validate(); err != nil {
		return result, err
	}
	if req.Query.Scope != r.config.Scope || req.MaxTokens <= 0 {
		return result, fmt.Errorf("%w: context scope mismatch or non-positive budget", memory.ErrInvalid)
	}
	rootLimit := req.Query.Limit
	if rootLimit == 0 {
		rootLimit = memory.DefaultRecallLimit
	}
	var groups []contextGroup
	// Later recall/tokenizer calls may outlive an earlier group's TTL. Apply
	// the same check on every return path, including partial failures.
	defer func() {
		if finalErr := r.finalize(ctx, &result, groups, req.MaxTokens); finalErr != nil {
			err = errors.Join(err, finalErr)
		}
	}()
	var failures []error
	selected := map[memory.MemoryRef]uint64{}
	omitted := func(record memory.Memory, section, reason string) {
		result.Omissions = append(result.Omissions, ContextOmission{Snapshot: snapshotOf(record), Section: section, Reason: reason})
	}
	for _, input := range r.config.Inputs {
		if ctx.Err() != nil {
			failures = append(failures, ctx.Err())
			break
		}
		if input.Select != nil && !input.Select(req.Query) {
			continue
		}
		query := req.Query
		query.Scope = input.Scope
		query.Limit = input.Limit
		if input.Recent {
			query.Text = ""
		}
		recalled, recallErr := input.Source.Recall(ctx, query)
		if recallErr != nil {
			failures = append(failures, fmt.Errorf("context %s: %w", input.Name, recallErr))
		}
		result.Recall.Branches = append(result.Recall.Branches, memory.ReportBranch(input.Name, true, len(recalled.Candidates), recallErr, recalled.Branches))
		local := pack.Bundle{}
		processed := 0
		for _, candidate := range recalled.Candidates {
			if ctx.Err() != nil {
				break
			}
			if len(result.Ranked) >= rootLimit || processed >= input.Limit {
				break
			}
			record := candidate.Memory.Clone()
			if record.Ref.Partition != (memory.Partition{Scope: input.Scope, Layer: input.Layer}) || record.Ref.Validate() != nil || record.Version == 0 || math.IsNaN(candidate.RawScore) || math.IsInf(candidate.RawScore, 0) {
				failures = append(failures, fmt.Errorf("%w: context %s returned foreign or malformed candidate", memory.ErrInvalid, input.Name))
				continue
			}
			if !record.VisibleAt(time.Now()) {
				omitted(record, input.Name, "not_visible")
				continue
			}
			processed++
			candidate.Memory = record
			result.Recall.Candidates = append(result.Recall.Candidates, candidate)
			if version, ok := selected[record.Ref]; ok {
				if version != record.Version {
					failures = append(failures, fmt.Errorf("%w: conflicting context versions", store.ErrConflict))
				}
				omitted(record, input.Name, "duplicate")
				continue
			}
			evidence, evidenceErr := r.evidence(ctx, record, input.RequireEvidence)
			if evidenceErr != nil {
				failures = append(failures, fmt.Errorf("evidence for %s/%s: %w", input.Name, record.Ref.ID, evidenceErr))
				omitted(record, input.Name, "evidence_unavailable")
				continue
			}
			status := "not_requested"
			if input.RequireEvidence || len(evidence) > 0 {
				status = "complete"
			}
			group := []pack.Item{contextItem(record, input.Name, status)}
			for _, source := range evidence {
				group = append(group, contextItem(source, "evidence", "not_requested"))
			}
			if !input.RequireEvidence && duplicateText(result.Bundle.Items, group[0]) {
				omitted(record, input.Name, "duplicate_content_and_sources")
				continue
			}
			next, mergeErr := mergeContext(result.Bundle, group)
			if mergeErr != nil {
				failures = append(failures, mergeErr)
				omitted(record, input.Name, "version_conflict")
				continue
			}
			// Count the complete proposed output, including all labels and source lists.
			count, countErr := r.count(ctx, next)
			if countErr != nil {
				return result, errors.Join(append(failures, countErr)...)
			}
			if count > req.MaxTokens {
				omitted(record, input.Name, "token_budget")
				continue
			}
			localNext, mergeErr := mergeContext(local, group)
			if mergeErr != nil {
				return result, errors.Join(append(failures, mergeErr)...)
			}
			if input.MaxTokens > 0 {
				localCount, countErr := r.count(ctx, localNext)
				if countErr != nil {
					return result, errors.Join(append(failures, countErr)...)
				}
				if localCount > input.MaxTokens {
					omitted(record, input.Name, "input_token_budget")
					continue
				}
			}
			// A model/tokenizer call can outlive the TTL. Do not accept expired groups.
			valid := record.VisibleAt(time.Now())
			for _, source := range evidence {
				valid = valid && source.VisibleAt(time.Now())
			}
			if !valid {
				omitted(record, input.Name, "expired_during_assembly")
				failures = append(failures, store.ErrConflict)
				continue
			}
			if ctx.Err() != nil {
				break
			}
			next.TokenCount = count
			result.Bundle = next
			local = localNext
			for _, item := range group {
				selected[item.Snapshot.Ref] = item.Snapshot.Version
			}
			ranked := rank.RankedCandidate{Candidate: candidate, Score: 0}
			result.Ranked = append(result.Ranked, ranked)
			groups = append(groups, contextGroup{items: group, ranked: ranked})
		}
	}
	if ctx.Err() != nil {
		failures = append(failures, ctx.Err())
	}
	return result, errors.Join(failures...)
}

func (r *LayeredContext) count(ctx context.Context, bundle pack.Bundle) (int, error) {
	text, err := pack.RenderContext(bundle)
	if err != nil {
		return 0, err
	}
	count, err := r.config.Counter.Count(ctx, text)
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if count < 0 {
		return 0, fmt.Errorf("%w: negative tokenizer count", memory.ErrInvalid)
	}
	return count, nil
}

func (r *LayeredContext) evidence(ctx context.Context, record memory.Memory, required bool) ([]memory.Memory, error) {
	var refs []memory.VersionedRef
	externalRefs := make(map[memory.VersionedRef]bool)
	var external []memory.SourceRef
	for _, source := range record.Sources {
		if source.Memory != nil {
			refs = append(refs, memory.VersionedRef{Ref: *source.Memory, Version: source.Version})
		} else if required {
			external = append(external, source)
		}
	}
	if len(external) > 0 {
		if r.config.ResolveSources == nil {
			return nil, fmt.Errorf("%w: external sources cannot be resolved", memory.ErrNotFound)
		}
		resolved, err := r.config.ResolveSources(ctx, record.Clone())
		if err != nil {
			return nil, err
		}
		for _, ref := range resolved {
			externalRefs[ref] = true
		}
		refs = append(refs, resolved...)
	}
	unique := map[memory.MemoryRef]uint64{}
	unrelated := false
	var out []memory.Memory
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := ref.Validate(); err != nil {
			return nil, err
		}
		allowed := false
		for _, p := range r.config.EvidencePartitions {
			if p == ref.Ref.Partition {
				allowed = true
				break
			}
		}
		if !allowed || r.config.Reader == nil {
			return nil, fmt.Errorf("%w: evidence partition is not authorized", memory.ErrInvalid)
		}
		if version, ok := unique[ref.Ref]; ok {
			if version != ref.Version {
				return nil, store.ErrConflict
			}
			continue
		}
		if len(unique) >= r.config.EvidenceLimit {
			return nil, fmt.Errorf("%w: evidence limit exceeded", memory.ErrInvalid)
		}
		unique[ref.Ref] = ref.Version
		source, err := r.config.Reader.Get(ctx, ref.Ref)
		if err != nil {
			return nil, err
		}
		if source.Ref != ref.Ref || source.Version != ref.Version || !source.VisibleAt(time.Now()) {
			return nil, fmt.Errorf("%w: stale or invalid evidence", store.ErrConflict)
		}
		if source.Ref == record.Ref {
			return nil, fmt.Errorf("%w: a record cannot support itself", memory.ErrInvalid)
		}
		if externalRefs[ref] {
			matches := false
			for _, claim := range external {
				for _, origin := range source.Sources {
					if origin.Memory == nil && origin.ID == claim.ID && origin.Role == claim.Role {
						matches = true
					}
				}
			}
			if !matches {
				unrelated = true
				continue
			}
		}
		out = append(out, source.Clone())
	}
	if required && len(out) == 0 {
		return nil, fmt.Errorf("%w: no supporting evidence", memory.ErrNotFound)
	}
	for _, claim := range external {
		found := false
		if strings.TrimSpace(claim.ID) == "" {
			return nil, fmt.Errorf("%w: empty external source ID", memory.ErrInvalid)
		}
		for _, source := range out {
			for _, origin := range source.Sources {
				if origin.Memory == nil && origin.ID == claim.ID && origin.Role == claim.Role {
					found = true
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("%w: external source is not supported by returned evidence", memory.ErrNotFound)
		}
	}
	if unrelated {
		return nil, fmt.Errorf("%w: resolved evidence does not match a declared source", memory.ErrInvalid)
	}
	return out, nil
}

func mergeContext(base pack.Bundle, group []pack.Item) (pack.Bundle, error) {
	next := pack.Bundle{Items: append([]pack.Item(nil), base.Items...)}
	seen := map[memory.MemoryRef]uint64{}
	for _, item := range next.Items {
		seen[item.Snapshot.Ref] = item.Snapshot.Version
	}
	for _, item := range group {
		if version, ok := seen[item.Snapshot.Ref]; ok {
			if version != item.Snapshot.Version {
				return pack.Bundle{}, store.ErrConflict
			}
			continue
		}
		// A canonical original replaces a same-source raw working copy even
		// when their scopes/refs differ. Keep the canonical reference so facts
		// continue pointing to evidence actually present in the payload.
		if item.Metadata != nil && item.Metadata.Section == "evidence" {
			kept := next.Items[:0]
			for _, previous := range next.Items {
				rawCopy := previous.Metadata != nil && previous.Metadata.Section != "evidence" && (previous.Metadata.Kind == memory.KindRaw || previous.Metadata.Kind == memory.KindEvent)
				if rawCopy && duplicateText([]pack.Item{previous}, item) {
					delete(seen, previous.Snapshot.Ref)
					continue
				}
				kept = append(kept, previous)
			}
			next.Items = kept
		}
		seen[item.Snapshot.Ref] = item.Snapshot.Version
		next.Items = append(next.Items, item)
	}
	sourceKeys := map[string]bool{}
	for _, item := range next.Items {
		for _, source := range item.Sources {
			key, err := json.Marshal(source)
			if err != nil {
				return pack.Bundle{}, err
			}
			if !sourceKeys[string(key)] {
				sourceKeys[string(key)] = true
				next.Sources = append(next.Sources, source)
			}
		}
	}
	return next, nil
}

func duplicateText(items []pack.Item, next pack.Item) bool {
	if len(next.Sources) == 0 {
		return false
	}
	key := func(sources []memory.SourceRef) string {
		keys := map[string]bool{}
		for _, source := range sources {
			b, _ := json.Marshal(source)
			keys[string(b)] = true
		}
		b, _ := json.Marshal(keys)
		return string(b)
	}
	for _, item := range items {
		if item.Content == next.Content && key(item.Sources) == key(next.Sources) {
			return true
		}
	}
	return false
}
