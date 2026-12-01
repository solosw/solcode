package retrieve

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/rank"
	"github.com/solosw/gomemory/store"
)

// GraphConfig adds bounded graph recall between a base retriever (normally
// hybrid without reranking) and a final reranker. Base candidates are retained;
// GraphLimit bounds additional candidates, not the final result count.
type GraphConfig struct {
	Base     memory.Retriever
	Reader   store.Reader
	Index    store.GraphReader
	Reranker rank.Reranker
	// NeighborReranker selects neighbors using the query after authoritative reads.
	// Nil retains index ordering. NeighborCandidates bounds reads per node;
	// NeighborLimit bounds expansion AFTER ranking and duplicate filtering.
	NeighborReranker   rank.Reranker
	NeighborCandidates int
	// Selector optionally chooses a complementary evidence set after ranking.
	Selector rank.Reranker
	// SelectionLimit bounds direct candidates shown to Selector; graph additions
	// remain eligible even when their individual document scores are low.
	SelectionLimit                                             int
	CandidateLimit, SeedLimit, NeighborLimit, GraphLimit, Hops int
}
type Graph struct{ config GraphConfig }

func NewGraph(c GraphConfig) (*Graph, error) {
	if c.Base == nil || c.Reader == nil || c.Index == nil || c.Reranker == nil || c.CandidateLimit < 0 || c.SeedLimit < 0 || c.NeighborLimit < 0 || c.GraphLimit < 0 || c.NeighborCandidates < 0 || c.SelectionLimit < 0 || c.Hops < 0 || c.Hops > 2 {
		return nil, fmt.Errorf("%w: invalid graph retrieval configuration", memory.ErrInvalid)
	}
	if c.CandidateLimit == 0 {
		c.CandidateLimit = 50
	}
	if c.SeedLimit == 0 {
		c.SeedLimit = 5
	}
	if c.NeighborLimit == 0 {
		c.NeighborLimit = 4
	}
	if c.NeighborCandidates == 0 {
		c.NeighborCandidates = c.NeighborLimit
		if c.NeighborReranker != nil {
			c.NeighborCandidates = max(32, c.NeighborLimit)
		}
	}
	if c.NeighborCandidates < c.NeighborLimit {
		return nil, fmt.Errorf("%w: neighbor scan must cover expansion limit", memory.ErrInvalid)
	}
	if c.GraphLimit == 0 {
		c.GraphLimit = 25
	}
	if c.Hops == 0 {
		c.Hops = 1
	}
	return &Graph{config: c}, nil
}
func (g *Graph) Retrieve(ctx context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
	result, err := g.RetrieveGraph(ctx, req)
	return result.Candidates, err
}

func (g *Graph) RetrieveGraph(ctx context.Context, req memory.RetrieveRequest) (memory.RecallResult, error) {
	trace := newGraphTrace(req, g.config)
	candidates, err := g.retrieve(ctx, req, trace)
	if err != nil {
		return memory.RecallResult{}, err
	}
	return finishGraphRecall(ctx, g.config.Reader, memory.Partition{Scope: req.Scope, Layer: req.Layer}, trace.data, candidates)
}

func (g *Graph) retrieve(ctx context.Context, req memory.RetrieveRequest, trace *graphTrace) ([]memory.Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	c := g.config
	p := memory.Partition{Scope: req.Scope, Layer: req.Layer}
	limit := req.Limit
	if limit == 0 {
		limit = memory.DefaultRecallLimit
	}
	baseReq := req
	baseReq.Limit = max(limit, c.CandidateLimit)
	seeds, err := c.Base.Retrieve(ctx, baseReq)
	if err != nil {
		return nil, err
	}
	if len(seeds) > baseReq.Limit {
		return nil, fmt.Errorf("%w: base exceeded graph candidate budget", memory.ErrInvalid)
	}
	allowed := map[memory.MemoryRef]memory.Candidate{}
	pool := []memory.Candidate{}
	for _, candidate := range seeds {
		m := candidate.Memory
		if m.Ref.Partition != p || m.Ref.Validate() != nil || m.Version == 0 || math.IsNaN(candidate.RawScore) || math.IsInf(candidate.RawScore, 0) {
			return nil, fmt.Errorf("%w: invalid graph seed", memory.ErrInvalid)
		}
		current, err := c.Reader.Get(ctx, m.Ref)
		if errors.Is(err, memory.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !current.VisibleAt(time.Now()) || current.Version != m.Version {
			continue
		}
		if !reflect.DeepEqual(current, m) {
			return nil, fmt.Errorf("%w: graph seed differs from authoritative record", memory.ErrInvalid)
		}
		if _, ok := allowed[m.Ref]; ok {
			continue
		}
		if err := trace.observe(current); err != nil {
			return nil, err
		}
		trace.data.Paths = append(trace.data.Paths, memory.GraphPath{Query: req.Text, Nodes: []memory.VersionedRef{{Ref: m.Ref, Version: m.Version}}})
		candidate.Memory = current.Clone()
		allowed[m.Ref] = candidate
		pool = append(pool, candidate)
	}
	type visit struct {
		snapshot memory.VersionedRef
		depth    int
		path     string
		route    memory.GraphPath
	}
	queue := []visit{}
	visited := map[memory.VersionedRef]bool{}
	for _, candidate := range pool[:min(len(pool), c.SeedLimit)] {
		v := memory.VersionedRef{Ref: candidate.Memory.Ref, Version: candidate.Memory.Version}
		visited[v] = true
		trace.data.Traversals[0].Seeds = append(trace.data.Traversals[0].Seeds, v)
		queue = append(queue, visit{snapshot: v, path: v.Ref.ID, route: memory.GraphPath{Query: req.Text, Nodes: []memory.VersionedRef{v}}})
	}
	if len(pool) > c.SeedLimit {
		trace.stop("seed_limit")
	}
	added := 0
	for len(queue) > 0 && added < c.GraphLimit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		node := queue[0]
		queue = queue[1:]
		if node.depth >= c.Hops {
			trace.stop("hops_limit")
			continue
		}
		current, err := c.Reader.Get(ctx, node.snapshot.Ref)
		if errors.Is(err, memory.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if current.Ref != node.snapshot.Ref || current.Version != node.snapshot.Version || !current.VisibleAt(time.Now()) {
			continue
		}
		if err := trace.observe(current); err != nil {
			return nil, err
		}
		trace.data.Traversals[0].ExpandedNodes++
		edges, err := c.Index.Neighbors(ctx, store.GraphQuery{Source: node.snapshot, Limit: c.NeighborCandidates})
		if err != nil {
			return nil, err
		}
		if len(edges) > c.NeighborCandidates {
			return nil, fmt.Errorf("%w: graph exceeded neighbor budget", memory.ErrInvalid)
		}
		trace.data.Traversals[0].ExaminedEdges += len(edges)
		if len(edges) == c.NeighborCandidates {
			trace.stop("neighbor_scan_limit")
		}
		neighbors := []memory.Candidate{}
		neighborAllowed := map[memory.MemoryRef]memory.Candidate{}
		neighborPaths := map[memory.MemoryRef]string{}
		neighborRoutes := map[memory.MemoryRef]memory.GraphPath{}
		for _, edge := range edges {
			if err := edge.Validate(p); err != nil {
				return nil, err
			}
			target := edge.To
			if edge.From != node.snapshot {
				if edge.To != node.snapshot {
					return nil, fmt.Errorf("%w: unrelated graph edge", memory.ErrInvalid)
				}
				target = edge.From
			}
			m, err := c.Reader.Get(ctx, target.Ref)
			if errors.Is(err, memory.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if m.Ref != target.Ref || m.Version != target.Version || !m.VisibleAt(time.Now()) {
				continue
			}
			if err := trace.observe(m); err != nil {
				return nil, err
			}
			edgeIndex := trace.edge(edge)
			if visited[target] {
				continue
			}
			if _, ok := allowed[m.Ref]; ok && node.depth+1 == c.Hops {
				continue
			}
			if _, ok := neighborAllowed[m.Ref]; ok {
				continue
			}
			path := node.path + " --" + edge.Relation + "--> " + target.Ref.ID
			candidate := memory.Candidate{Memory: m.Clone(), Channel: "graph", RawScore: edge.Strength, Explanation: fmt.Sprintf("%s; basis: %s; hops: %d", path, edge.Basis, node.depth+1)}
			neighborAllowed[m.Ref] = candidate
			neighborPaths[m.Ref] = path
			neighborRoutes[m.Ref] = extendGraphPath(node.route, edgeIndex, target)
			neighbors = append(neighbors, candidate)
		}
		if c.NeighborReranker != nil && len(neighbors) > 0 {
			ranked, err := c.NeighborReranker.Rerank(ctx, rank.RerankRequest{Query: req.Query, Candidates: hybridClone(neighbors), Limit: len(neighbors)})
			if err != nil {
				return nil, err
			}
			clean, err := hybridValidate(ranked.Candidates, neighborAllowed, len(neighbors), p)
			if err != nil {
				return nil, err
			}
			neighbors = nil
			for _, item := range clean {
				neighbors = append(neighbors, neighborAllowed[item.Candidate.Memory.Ref])
			}
		}
		if len(neighbors) > c.NeighborLimit {
			trace.stop("neighbor_limit")
		}
		for _, candidate := range neighbors[:min(len(neighbors), c.NeighborLimit)] {
			m := candidate.Memory
			if _, ok := allowed[m.Ref]; !ok {
				allowed[m.Ref] = candidate
				pool = append(pool, candidate)
				added++
			}
			target := memory.VersionedRef{Ref: m.Ref, Version: m.Version}
			visited[target] = true
			trace.data.Paths = append(trace.data.Paths, neighborRoutes[m.Ref])
			queue = append(queue, visit{snapshot: target, depth: node.depth + 1, path: neighborPaths[m.Ref], route: neighborRoutes[m.Ref]})
			if added == c.GraphLimit {
				break
			}
		}
	}
	trace.data.Traversals[0].AddedNodes = added
	if added == c.GraphLimit {
		trace.stop("graph_limit")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(pool) == 0 {
		return nil, nil
	}
	rankLimit := limit
	if c.Selector != nil {
		rankLimit = len(pool)
	}
	ranked, err := c.Reranker.Rerank(ctx, rank.RerankRequest{Query: req.Query, Candidates: hybridClone(pool), Limit: rankLimit})
	if err != nil {
		return nil, err
	}
	clean, err := hybridValidate(ranked.Candidates, allowed, rankLimit, p)
	if err != nil {
		return nil, err
	}
	if c.Selector != nil && len(clean) > 0 {
		candidates := []memory.Candidate{}
		selectorAllowed := map[memory.MemoryRef]memory.Candidate{}
		for i, item := range clean {
			candidate := allowed[item.Candidate.Memory.Ref]
			if c.SelectionLimit > 0 && i >= max(limit, c.SelectionLimit) && candidate.Channel != "graph" {
				continue
			}
			candidate.RawScore = item.Score
			candidates = append(candidates, candidate)
			selectorAllowed[candidate.Memory.Ref] = candidate
		}
		selected, err := c.Selector.Rerank(ctx, rank.RerankRequest{Query: req.Query, Candidates: hybridClone(candidates), Limit: limit})
		if err != nil {
			return nil, err
		}
		clean, err = hybridValidate(selected.Candidates, selectorAllowed, limit, p)
		if err != nil {
			return nil, err
		}
	}
	if len(clean) > limit {
		clean = clean[:limit]
	}
	out := make([]memory.Candidate, 0, len(clean))
	for _, item := range clean {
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
			return nil, fmt.Errorf("%w: selected graph evidence differs from authoritative record", memory.ErrInvalid)
		}
		candidate.Memory = current.Clone()
		candidate.RawScore = item.Score
		if candidate.Channel != "graph" {
			candidate.Explanation = "base hybrid recall"
		}
		candidate.Channel = "hybrid-graph-rerank"
		out = append(out, candidate)
	}
	return out, ctx.Err()
}

var _ memory.GraphRetriever = (*Graph)(nil)
