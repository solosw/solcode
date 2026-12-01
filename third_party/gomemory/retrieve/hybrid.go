package retrieve

import (
	"context"
	"errors"
	"fmt"
	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/rank"
	"math"
	"reflect"
	"strings"
	"time"
)

// HybridConfig keeps retrieval, fusion and reranking independently injectable.
// CandidateLimit is per channel; FusionLimit is the rerank input budget. Zero
// budgets select 50. The request Limit is applied only after these stages.
// Cancellation before fusion returns validated completed-channel candidates in
// channel declaration order with original scores and hybrid-unfused:<name>
// labels. These partial results are not a fused ranking; no further stage runs.
type HybridConfig struct {
	Vector, Text                memory.Retriever
	Fuser                       rank.Fuser
	Reranker                    rank.Reranker
	CandidateLimit, FusionLimit int
}
type Hybrid struct{ config HybridConfig }

var _ memory.Retriever = (*Hybrid)(nil)

func NewHybrid(config HybridConfig) (*Hybrid, error) {
	if config.Vector == nil || config.Text == nil || config.Fuser == nil || config.CandidateLimit < 0 || config.FusionLimit < 0 {
		return nil, fmt.Errorf("%w: vector, text, fuser and nonnegative budgets required", memory.ErrInvalid)
	}
	if config.CandidateLimit == 0 {
		config.CandidateLimit = 50
	}
	if config.FusionLimit == 0 {
		config.FusionLimit = 50
	}
	return &Hybrid{config: config}, nil
}
func (h *Hybrid) Retrieve(ctx context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Text) == "" {
		return nil, fmt.Errorf("%w: hybrid query text required", memory.ErrInvalid)
	}
	limit := req.Limit
	if limit == 0 {
		limit = memory.DefaultRecallLimit
	}
	request := req
	request.Limit = max(limit, h.config.CandidateLimit)
	partition := memory.Partition{Scope: req.Scope, Layer: req.Layer}
	channels := make([]rank.Channel, 0, 2)
	var failures []error
	allowed := map[memory.MemoryRef]memory.Candidate{}
	conflicts := map[memory.MemoryRef]bool{}
	for i, path := range []memory.Retriever{h.config.Vector, h.config.Text} {
		if ctx.Err() != nil {
			break
		}
		candidates, err := path.Retrieve(ctx, request)
		if err != nil {
			failures = append(failures, err)
		}
		if len(candidates) > request.Limit {
			failures = append(failures, fmt.Errorf("%w: channel exceeded candidate limit", memory.ErrInvalid))
			candidates = candidates[:request.Limit]
		}
		clean := make([]memory.Candidate, 0, len(candidates))
		for _, candidate := range candidates {
			m := candidate.Memory
			if m.Ref.Partition != partition || m.Ref.Validate() != nil || m.Version == 0 || math.IsNaN(candidate.RawScore) || math.IsInf(candidate.RawScore, 0) {
				failures = append(failures, fmt.Errorf("%w: invalid hybrid input", memory.ErrInvalid))
				continue
			}
			if !m.VisibleAt(time.Now()) {
				continue
			}
			if previous, ok := allowed[m.Ref]; ok && !reflect.DeepEqual(previous.Memory, m) {
				conflicts[m.Ref] = true
				failures = append(failures, fmt.Errorf("%w: conflicting hybrid snapshots", memory.ErrInvalid))
			}
			candidate.Memory = m.Clone()
			clean = append(clean, candidate)
			allowed[m.Ref] = candidate
		}
		name := "vector"
		if i == 1 {
			name = "text"
		}
		channels = append(channels, rank.Channel{Name: name, Candidates: clean})
	}
	if ctx.Err() != nil {
		return hybridUnfused(channels, conflicts, limit), errors.Join(append(failures, ctx.Err())...)
	}
	// Each stage gets independent snapshots. Keep unmodified inputs for checking
	// provenance even when a supplied implementation modifies its arguments.
	fusionInput := rank.FusionRequest{Scope: req.Scope, Limit: max(limit, h.config.FusionLimit)}
	for _, channel := range channels {
		var consistent []memory.Candidate
		for _, candidate := range channel.Candidates {
			if conflicts[candidate.Memory.Ref] {
				delete(allowed, candidate.Memory.Ref)
				continue
			}
			consistent = append(consistent, candidate)
		}
		fusionInput.Channels = append(fusionInput.Channels, rank.Channel{Name: channel.Name, Candidates: hybridClone(consistent)})
	}
	fused, err := h.config.Fuser.Fuse(ctx, fusionInput)
	if err != nil {
		failures = append(failures, err)
	}
	ranked, validationErr := hybridValidate(fused.Candidates, allowed, fusionInput.Limit, partition)
	if validationErr != nil {
		failures = append(failures, validationErr)
	}
	channel := "hybrid-rrf"
	if h.config.Reranker != nil && ctx.Err() == nil && len(ranked) > 0 {
		candidates := make([]memory.Candidate, len(ranked))
		for i, item := range ranked {
			candidates[i] = item.Candidate
		}
		rerankAllowed := map[memory.MemoryRef]memory.Candidate{}
		for _, candidate := range candidates {
			rerankAllowed[candidate.Memory.Ref] = candidate
		}
		reranked, err := h.config.Reranker.Rerank(ctx, rank.RerankRequest{Query: req.Query, Candidates: hybridClone(candidates), Limit: limit})
		if err != nil {
			failures = append(failures, err)
		}
		ranked, validationErr = hybridValidate(reranked.Candidates, rerankAllowed, limit, partition)
		if validationErr != nil {
			failures = append(failures, validationErr)
		}
		channel = "hybrid-rerank"
	}
	candidates := make([]memory.Candidate, 0, min(limit, len(ranked)))
	for _, item := range ranked[:min(limit, len(ranked))] {
		candidate := item.Candidate
		candidate.Memory = candidate.Memory.Clone()
		candidate.RawScore = item.Score
		candidate.Channel = channel
		candidate.Explanation = "fused independent channel ranks; final limit applied after optional reranking"
		candidates = append(candidates, candidate)
	}
	if ctx.Err() != nil {
		failures = append(failures, ctx.Err())
	}
	return candidates, errors.Join(failures...)
}
func hybridClone(in []memory.Candidate) []memory.Candidate {
	out := make([]memory.Candidate, len(in))
	for i, c := range in {
		out[i] = c
		out[i].Memory = c.Memory.Clone()
	}
	return out
}
func hybridValidate(input []rank.RankedCandidate, allowed map[memory.MemoryRef]memory.Candidate, limit int, partition memory.Partition) ([]rank.RankedCandidate, error) {
	var failures []error
	if len(input) > limit {
		failures = append(failures, fmt.Errorf("%w: ranking exceeded limit", memory.ErrInvalid))
		input = input[:limit]
	}
	out := make([]rank.RankedCandidate, 0, len(input))
	seen := map[memory.MemoryRef]bool{}
	previousScore := math.Inf(1)
	for _, item := range input {
		if item.Score > previousScore {
			failures = append(failures, fmt.Errorf("%w: ranking must be best-first", memory.ErrInvalid))
			continue
		}
		previousScore = item.Score
		candidate := item.Candidate
		record := candidate.Memory
		original, ok := allowed[record.Ref]
		if !ok || record.Ref.Partition != partition || seen[record.Ref] || !reflect.DeepEqual(record, original.Memory) || math.IsNaN(item.Score) || math.IsInf(item.Score, 0) {
			failures = append(failures, fmt.Errorf("%w: ranking changed input snapshot or returned invalid score", memory.ErrInvalid))
			continue
		}
		if !record.VisibleAt(time.Now()) {
			continue
		}
		seen[record.Ref] = true
		item.Candidate.Memory = record.Clone()
		out = append(out, item)
	}
	return out, errors.Join(failures...)
}

// hybridUnfused preserves completed work on cancellation without invoking an
// injected Fuser with a replacement context or misrepresenting raw scores as
// comparable across channels. Every candidate was validated before collection.
func hybridUnfused(channels []rank.Channel, conflicts map[memory.MemoryRef]bool, limit int) []memory.Candidate {
	result := make([]memory.Candidate, 0)
	seen := make(map[memory.MemoryRef]bool)
	now := time.Now()
	for _, channel := range channels {
		for _, candidate := range channel.Candidates {
			ref := candidate.Memory.Ref
			if conflicts[ref] || seen[ref] || !candidate.Memory.VisibleAt(now) {
				continue
			}
			seen[ref] = true
			candidate.Memory = candidate.Memory.Clone()
			candidate.Channel = "hybrid-unfused:" + channel.Name
			candidate.Explanation = "cancelled before fusion; original channel order and raw score; not fused or reranked"
			result = append(result, candidate)
			if len(result) == limit {
				return result
			}
		}
	}
	return result
}
