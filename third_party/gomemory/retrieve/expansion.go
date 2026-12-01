package retrieve

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/rank"
	"github.com/solosw/gomemory/store"
)

// ExpansionConfig asks a host planner for bounded searches for missing facts.
// Base is the original recall path; Search should rerank each followup using
// that followup's own query. Planning never supplies records or answer text.
type ExpansionConfig struct {
	Base, Search                                         memory.Retriever
	Reader                                               store.Reader
	Plan                                                 func(context.Context, memory.Query, []memory.Candidate) ([]string, error)
	CandidateLimit, FollowupLimit, SeedLimit, MaxQueries int
}
type Expansion struct{ config ExpansionConfig }

func NewExpansion(c ExpansionConfig) (*Expansion, error) {
	if c.Base == nil || c.Search == nil || c.Reader == nil || c.Plan == nil || c.CandidateLimit < 0 || c.FollowupLimit < 0 || c.SeedLimit < 0 || c.MaxQueries < 0 {
		return nil, fmt.Errorf("%w: invalid expansion configuration", memory.ErrInvalid)
	}
	if c.CandidateLimit == 0 {
		c.CandidateLimit = 100
	}
	if c.FollowupLimit == 0 {
		c.FollowupLimit = 50
	}
	if c.SeedLimit == 0 {
		c.SeedLimit = 3
	}
	if c.MaxQueries == 0 {
		c.MaxQueries = 2
	}
	return &Expansion{config: c}, nil
}
func (e *Expansion) Retrieve(ctx context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
	result, err := e.RetrieveGraph(ctx, req)
	return result.Candidates, err
}

func (e *Expansion) RetrieveGraph(ctx context.Context, req memory.RetrieveRequest) (memory.RecallResult, error) {
	var graph *memory.Subgraph
	candidates, err := e.retrieve(ctx, req, &graph)
	if err != nil {
		return memory.RecallResult{}, err
	}
	return finishGraphRecall(ctx, e.config.Reader, memory.Partition{Scope: req.Scope, Layer: req.Layer}, graph, candidates)
}

func (e *Expansion) retrieve(ctx context.Context, req memory.RetrieveRequest, graph **memory.Subgraph) ([]memory.Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Text) == "" {
		return nil, fmt.Errorf("%w: expansion query text required", memory.ErrInvalid)
	}
	c := e.config
	p := memory.Partition{Scope: req.Scope, Layer: req.Layer}
	limit := req.Limit
	if limit == 0 {
		limit = memory.DefaultRecallLimit
	}
	allowed := map[memory.MemoryRef]memory.Candidate{}
	clean := func(in []memory.Candidate, budget int) ([]memory.Candidate, error) {
		if len(in) > budget {
			return nil, fmt.Errorf("%w: expansion path exceeded candidate limit", memory.ErrInvalid)
		}
		out := []memory.Candidate{}
		seen := map[memory.MemoryRef]bool{}
		for _, item := range in {
			m := item.Memory
			if m.Ref.Partition != p || m.Ref.Validate() != nil || m.Version == 0 || math.IsNaN(item.RawScore) || math.IsInf(item.RawScore, 0) || seen[m.Ref] {
				return nil, fmt.Errorf("%w: invalid expansion candidate", memory.ErrInvalid)
			}
			seen[m.Ref] = true
			if previous, ok := allowed[m.Ref]; ok && !reflect.DeepEqual(previous.Memory, m) {
				return nil, fmt.Errorf("%w: conflicting expansion snapshots", memory.ErrInvalid)
			}
			current, err := c.Reader.Get(ctx, m.Ref)
			if errors.Is(err, memory.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if current.Version != m.Version || !current.VisibleAt(time.Now()) {
				continue
			}
			if !reflect.DeepEqual(current, m) {
				return nil, fmt.Errorf("%w: expansion snapshot differs from authoritative record", memory.ErrInvalid)
			}
			item.Memory = current.Clone()
			out = append(out, item)
			if _, ok := allowed[m.Ref]; !ok {
				allowed[m.Ref] = item
			}
		}
		return out, nil
	}
	baseReq := req
	baseReq.Limit = max(limit, c.CandidateLimit)
	baseResult, err := memory.RetrieveGraph(ctx, c.Base, baseReq)
	base := baseResult.Candidates
	if err != nil {
		return nil, err
	}
	base, err = clean(base, baseReq.Limit)
	if err != nil {
		return nil, err
	}
	*graph = baseResult.Subgraph
	if *graph == nil {
		*graph = searchSubgraph(req.Text, base)
	}
	*graph, err = rehydrateSubgraph(ctx, c.Reader, p, *graph)
	if err != nil {
		return nil, err
	}
	queries, err := c.Plan(ctx, req.Query, hybridClone(base[:min(len(base), c.SeedLimit)]))
	if err != nil || ctx.Err() != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	if len(queries) > c.MaxQueries {
		return nil, fmt.Errorf("%w: planner exceeded query limit", memory.ErrInvalid)
	}
	channels := []rank.Channel{{Name: "base", Candidates: hybridClone(base)}}
	weights := map[string]float64{"base": 2}
	seenQueries := map[string]bool{strings.ToLower(strings.TrimSpace(req.Text)): true}
	for _, query := range queries {
		text := strings.TrimSpace(query)
		if text == "" || utf8.RuneCountInString(text) > 512 {
			return nil, fmt.Errorf("%w: invalid planned query", memory.ErrInvalid)
		}
		if seenQueries[strings.ToLower(text)] {
			continue
		}
		seenQueries[strings.ToLower(text)] = true
		followup := req
		followup.Text = text
		followup.Limit = max(limit, c.FollowupLimit)
		followupResult, err := memory.RetrieveGraph(ctx, c.Search, followup)
		candidates := followupResult.Candidates
		if err != nil {
			return nil, err
		}
		candidates, err = clean(candidates, followup.Limit)
		if err != nil {
			return nil, err
		}
		subgraph := followupResult.Subgraph
		if subgraph == nil {
			subgraph = searchSubgraph(text, candidates)
		}
		subgraph, err = rehydrateSubgraph(ctx, c.Reader, p, subgraph)
		if err != nil {
			return nil, err
		}
		*graph = memory.MergeSubgraphs(*graph, subgraph)
		if len(candidates) == 0 {
			continue
		}
		name := fmt.Sprintf("query-%d", len(channels))
		weights[name] = 1
		channels = append(channels, rank.Channel{Name: name, Candidates: hybridClone(candidates)})
	}
	novel := []memory.MemoryRef{}
	seenFinal := map[memory.MemoryRef]bool{}
	for _, item := range base[:min(limit, len(base))] {
		seenFinal[item.Memory.Ref] = true
	}
	for _, channel := range channels[1:] {
		ref := channel.Candidates[0].Memory.Ref
		if !seenFinal[ref] && len(novel) < limit {
			novel = append(novel, ref)
			seenFinal[ref] = true
		}
	}
	result := []rank.RankedCandidate{}
	if len(novel) == 0 {
		for _, item := range base[:min(limit, len(base))] {
			result = append(result, rank.RankedCandidate{Candidate: item, Score: item.RawScore})
		}
	} else if len(allowed) > 0 {
		fuser, err := rank.NewRRF(rank.RRFConfig{Constant: 60, Weights: weights})
		if err != nil {
			return nil, err
		}
		fused, err := fuser.Fuse(ctx, rank.FusionRequest{Scope: req.Scope, Limit: len(allowed), Channels: channels})
		if err != nil {
			return nil, err
		}
		ranked, err := hybridValidate(fused.Candidates, allowed, len(allowed), p)
		if err != nil {
			return nil, err
		}
		// Only a first result absent from the original final set reserves a slot.
		// Redundant followups cannot evict or reorder existing evidence.
		selected := map[memory.MemoryRef]bool{}
		for _, item := range base[:min(max(0, limit-len(novel)), len(base))] {
			selected[item.Memory.Ref] = true
		}
		for _, ref := range novel {
			selected[ref] = true
		}
		for _, item := range ranked {
			if len(selected) >= limit {
				break
			}
			selected[item.Candidate.Memory.Ref] = true
		}
		for _, item := range ranked {
			if selected[item.Candidate.Memory.Ref] {
				result = append(result, item)
			}
		}
	}
	out := []memory.Candidate{}
	for _, item := range result {
		candidate := allowed[item.Candidate.Memory.Ref]
		current, err := c.Reader.Get(ctx, candidate.Memory.Ref)
		if errors.Is(err, memory.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if current.Version != candidate.Memory.Version || !current.VisibleAt(time.Now()) {
			continue
		}
		if !reflect.DeepEqual(current, candidate.Memory) {
			return nil, fmt.Errorf("%w: selected expansion evidence differs from authoritative record", memory.ErrInvalid)
		}
		candidate.Memory = current.Clone()
		candidate.RawScore = item.Score
		candidate.Channel = "hybrid-graph-expand"
		if len(novel) == 0 {
			candidate.Explanation += "; original ranking retained; no novel followup first result"
		} else {
			candidate.Explanation += "; bounded missing-fact expansion; original/followup RRF weights 2/1"
		}
		out = append(out, candidate)
	}
	return out, ctx.Err()
}

var _ memory.GraphRetriever = (*Expansion)(nil)
