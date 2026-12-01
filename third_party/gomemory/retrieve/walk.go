package retrieve

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/rank"
	"github.com/solosw/gomemory/store"
)

// Walk runs after ranked recall and missing-fact searches. It scores complete
// discovery chains in batches and continues from admitted endpoints. All limits
// are per call; TimeBudget applies only to traversal, not Base or final reads.
type WalkConfig struct {
	Base                                                         memory.Retriever
	Reader                                                       store.Reader
	Index                                                        store.GraphReader
	Scorer                                                       rank.TextScorer
	CandidateLimit, SeedLimit, FrontierLimit, NeighborCandidates int
	// PathCandidates caps candidates sent to the expensive complete-document scorer.
	// Neighbor paths are cheaply filtered by query-term overlap first.
	PathCandidates, NodeLimit, EdgeLimit, Hops, AnchorCount int
	TimeBudget                                                   time.Duration
}
type Walk struct{ config WalkConfig }

func NewWalk(c WalkConfig) (*Walk, error) {
	if c.Base == nil || c.Reader == nil || c.Index == nil || c.Scorer == nil || c.CandidateLimit < 0 || c.SeedLimit < 0 || c.FrontierLimit < 0 || c.NeighborCandidates < 0 || c.PathCandidates < 0 || c.NodeLimit < 0 || c.EdgeLimit < 0 || c.Hops < 0 || c.AnchorCount < 0 || c.TimeBudget < 0 {
		return nil, fmt.Errorf("%w: invalid walk configuration", memory.ErrInvalid)
	}
	if c.CandidateLimit == 0 {
		c.CandidateLimit = 100
	}
	if c.SeedLimit == 0 {
		c.SeedLimit = 12
	}
	if c.FrontierLimit == 0 {
		c.FrontierLimit = 12
	}
	if c.NeighborCandidates == 0 {
		c.NeighborCandidates = 24
	}
	if c.PathCandidates == 0 {
		c.PathCandidates = 24
	}
	if c.NodeLimit == 0 {
		c.NodeLimit = max(160, c.CandidateLimit)
	}
	if c.EdgeLimit == 0 {
		c.EdgeLimit = 1024
	}
	if c.Hops == 0 {
		c.Hops = 6
	}
	if c.TimeBudget == 0 {
		c.TimeBudget = 1500 * time.Millisecond
	}
	if c.NodeLimit < c.CandidateLimit || c.SeedLimit > c.NodeLimit {
		return nil, fmt.Errorf("%w: walk node budget must cover candidates and seeds", memory.ErrInvalid)
	}
	return &Walk{config: c}, nil
}
func (w *Walk) Retrieve(ctx context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
	result, err := w.RetrieveGraph(ctx, req)
	return result.Candidates, err
}
func (w *Walk) RetrieveGraph(ctx context.Context, req memory.RetrieveRequest) (memory.RecallResult, error) {
	if err := ctx.Err(); err != nil {
		return memory.RecallResult{}, err
	}
	if err := req.Validate(); err != nil {
		return memory.RecallResult{}, err
	}
	if strings.TrimSpace(req.Text) == "" {
		return memory.RecallResult{}, fmt.Errorf("%w: walk query required", memory.ErrInvalid)
	}
	c := w.config
	limit := req.Limit
	if limit == 0 {
		limit = memory.DefaultRecallLimit
	}
	baseReq := req
	baseReq.Limit = max(limit, c.CandidateLimit)
	if baseReq.Limit > c.NodeLimit {
		return memory.RecallResult{}, fmt.Errorf("%w: query exceeds walk node budget", memory.ErrInvalid)
	}
	base, err := memory.RetrieveGraph(ctx, c.Base, baseReq)
	if err != nil {
		return memory.RecallResult{}, err
	}
	if len(base.Candidates) > baseReq.Limit {
		return memory.RecallResult{}, fmt.Errorf("%w: walk base exceeded candidate limit", memory.ErrInvalid)
	}
	p := memory.Partition{Scope: req.Scope, Layer: req.Layer}
	if base.Subgraph == nil {
		base.Subgraph = searchSubgraph(req.Text, base.Candidates)
	}
	g, err := rehydrateSubgraph(ctx, c.Reader, p, base.Subgraph)
	if err != nil {
		return memory.RecallResult{}, err
	}
	snapshots := map[memory.VersionedRef]memory.Memory{}
	for _, m := range g.Nodes {
		snapshots[memory.VersionedRef{Ref: m.Ref, Version: m.Version}] = m
	}
	if len(snapshots) > c.NodeLimit {
		return memory.RecallResult{}, fmt.Errorf("%w: base subgraph exceeds node budget", memory.ErrInvalid)
	}
	allowed := map[memory.MemoryRef]memory.Candidate{}
	ordered := []memory.Candidate{}
	for _, candidate := range base.Candidates {
		m := candidate.Memory
		v := memory.VersionedRef{Ref: m.Ref, Version: m.Version}
		if m.Ref.Partition != p || m.Ref.Validate() != nil || m.Version == 0 || math.IsNaN(candidate.RawScore) || math.IsInf(candidate.RawScore, 0) {
			return memory.RecallResult{}, fmt.Errorf("%w: invalid walk candidate", memory.ErrInvalid)
		}
		if _, ok := allowed[m.Ref]; ok {
			return memory.RecallResult{}, fmt.Errorf("%w: duplicate walk candidate", memory.ErrInvalid)
		}
		snapshot, ok := snapshots[v]
		if !ok {
			continue
		}
		if !reflect.DeepEqual(snapshot, m) {
			return memory.RecallResult{}, fmt.Errorf("%w: walk candidate differs from snapshot", memory.ErrInvalid)
		}
		candidate.Memory = m.Clone()
		allowed[m.Ref] = candidate
		ordered = append(ordered, candidate)
	}
	initialNodes := len(snapshots)
	// Base subgraph rehydration just verified these snapshots. Reuse them within
	// this bounded call; finishGraphRecall performs a fresh authoritative read
	// before anything is returned, so this avoids repeated random SQLite Gets.
	verified := make(map[memory.MemoryRef]memory.Memory, len(g.Nodes))
	for _, record := range g.Nodes {
		verified[record.Ref] = record.Clone()
	}
	readSnapshot := func(ctx context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		if record, ok := verified[ref]; ok {
			return record.Clone(), nil
		}
		record, err := c.Reader.Get(ctx, ref)
		if err == nil {
			verified[ref] = record.Clone()
		}
		return record, err
	}
	started := time.Now()
	walkCtx, cancel := context.WithTimeout(ctx, c.TimeBudget)
	defer cancel()
	state := memory.GraphTraversal{Query: req.Text, Partition: p, Limits: memory.GraphLimits{Candidates: baseReq.Limit, Seeds: c.SeedLimit, NeighborCandidates: c.NeighborCandidates, Neighbors: c.FrontierLimit, AddedNodes: c.NodeLimit - initialNodes, Hops: c.Hops, PathCandidates: c.PathCandidates, Nodes: c.NodeLimit, Edges: c.EdgeLimit, Frontier: c.FrontierLimit, TimeBudgetMS: c.TimeBudget.Milliseconds()}}
	stop := func(reason string) {
		g.MarkTruncated(reason)
		state.Truncated = true
		for _, old := range state.StopReasons {
			if old == reason {
				return
			}
		}
		state.StopReasons = append(state.StopReasons, reason)
	}
	score := func(documents []string) ([]float64, error) {
		scores, e := c.Scorer.Score(walkCtx, req.Text, append([]string(nil), documents...))
		if e != nil {
			return nil, e
		}
		if len(scores) != len(documents) {
			return nil, fmt.Errorf("%w: incomplete path scores", memory.ErrInvalid)
		}
		for _, value := range scores {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return nil, fmt.Errorf("%w: nonfinite path score", memory.ErrInvalid)
			}
		}
		state.ScoredPaths += len(scores)
		return scores, walkCtx.Err()
	}
	softTimeout := func(e error) bool {
		return ctx.Err() == nil && errors.Is(e, context.DeadlineExceeded) && walkCtx.Err() != nil
	}
	directScoreCount := min(len(ordered), c.PathCandidates)
	documents := make([]string, directScoreCount)
	for i, item := range ordered[:directScoreCount] {
		documents[i] = item.Memory.Content
	}
	scores, err := score(documents)
	timedOut := false
	if err != nil {
		if !softTimeout(err) {
			return memory.RecallResult{}, err
		}
		stop("time_budget")
		timedOut = true
	} else {
		for i, item := range ordered[:directScoreCount] {
			item.RawScore = scores[i]
			allowed[item.Memory.Ref] = item
		}
		for i := range g.Paths {
			path := &g.Paths[i]
			if len(path.Nodes) == 1 {
				if item, ok := allowed[path.Nodes[0].Ref]; ok {
					path.Score = item.RawScore
					path.Scored = true
				}
			}
		}
	}
	seeds := []memory.VersionedRef{}
	seenSeeds := map[memory.VersionedRef]bool{}
	addSeed := func(v memory.VersionedRef) {
		if !seenSeeds[v] && len(seeds) < c.SeedLimit {
			if _, ok := snapshots[v]; ok {
				seenSeeds[v] = true
				seeds = append(seeds, v)
			}
		}
	}
	// First results from followup queries remain traversal roots even when their
	// original-question document rank was low.
	for _, path := range g.Paths {
		if len(path.Nodes) == 1 && path.Query != req.Text && path.Rank == 1 {
			addSeed(path.Nodes[0])
		}
	}
	for _, item := range ordered {
		addSeed(memory.VersionedRef{Ref: item.Memory.Ref, Version: item.Memory.Version})
	}
	state.Seeds = append([]memory.VersionedRef(nil), seeds...)
	if len(ordered) > len(seeds) {
		stop("seed_limit")
	}
	frontier := []memory.GraphPath{}
	visited := map[memory.VersionedRef]bool{}
	for _, seed := range seeds {
		frontier = append(frontier, memory.GraphPath{Query: req.Text, Nodes: []memory.VersionedRef{seed}})
		visited[seed] = true
	}
	type prospect struct {
		path   memory.GraphPath
		edge   memory.Relation
		memory memory.Memory
		score  float64
	}
	edgeIndexes := map[memory.Relation]int{}
	for i, edge := range g.Edges {
		edgeIndexes[edge] = i
	}
	for depth := 0; depth < c.Hops && len(frontier) > 0 && !timedOut; depth++ {
		prospects := []prospect{}
		proposed := map[memory.VersionedRef]bool{}
		for _, route := range frontier {
			if walkCtx.Err() != nil {
				break
			}
			remaining := c.EdgeLimit - state.ExaminedEdges
			if remaining <= 0 {
				stop("edge_limit")
				break
			}
			source := route.Nodes[len(route.Nodes)-1]
			current, e := readSnapshot(walkCtx, source.Ref)
			if errors.Is(e, memory.ErrNotFound) {
				stop("records_changed")
				continue
			}
			if e != nil {
				err = e
				break
			}
			if current.Ref != source.Ref || current.Version != source.Version || !current.VisibleAt(time.Now()) {
				stop("records_changed")
				continue
			}
			if !reflect.DeepEqual(current, snapshots[source]) {
				return memory.RecallResult{}, fmt.Errorf("%w: changed walk source snapshot", memory.ErrInvalid)
			}
			scan := min(c.NeighborCandidates, remaining)
			edges, e := c.Index.Neighbors(walkCtx, store.GraphQuery{Source: source, Limit: scan})
			if e != nil {
				err = e
				break
			}
			if len(edges) > scan {
				return memory.RecallResult{}, fmt.Errorf("%w: walk index exceeded edge limit", memory.ErrInvalid)
			}
			state.ExpandedNodes++
			state.ExaminedEdges += len(edges)
			if len(edges) == c.NeighborCandidates {
				stop("neighbor_scan_limit")
			}
			for _, edge := range edges {
				if e := edge.Validate(p); e != nil {
					return memory.RecallResult{}, e
				}
				target := edge.To
				if edge.From != source {
					if edge.To != source {
						return memory.RecallResult{}, fmt.Errorf("%w: unrelated walk edge", memory.ErrInvalid)
					}
					target = edge.From
				}
				if visited[target] || proposed[target] {
					continue
				}
				m, e := readSnapshot(walkCtx, target.Ref)
				if errors.Is(e, memory.ErrNotFound) {
					continue
				}
				if e != nil {
					err = e
					break
				}
				if m.Ref != target.Ref || m.Version != target.Version || !m.VisibleAt(time.Now()) {
					continue
				}
				if old, ok := snapshots[target]; ok && !reflect.DeepEqual(old, m) {
					return memory.RecallResult{}, fmt.Errorf("%w: changed walk target snapshot", memory.ErrInvalid)
				}
				proposed[target] = true
				relation := memory.Relation{From: edge.From, To: edge.To, Type: edge.Relation, Basis: edge.Basis, Strength: edge.Strength}
				next := memory.GraphPath{Query: req.Text, Nodes: append(append([]memory.VersionedRef(nil), route.Nodes...), target), Edges: append([]int(nil), route.Edges...)}
				prospects = append(prospects, prospect{path: next, edge: relation, memory: m.Clone()})
			}
			if err != nil {
				break
			}
		}
		if err != nil || walkCtx.Err() != nil {
			if ctx.Err() != nil {
				return memory.RecallResult{}, ctx.Err()
			}
			if softTimeout(err) || walkCtx.Err() != nil {
				stop("time_budget")
				timedOut = true
				break
			}
			return memory.RecallResult{}, err
		}
		if len(prospects) == 0 {
			frontier = nil
			break
		}
		documents = make([]string, len(prospects))
		for i, item := range prospects {
			documents[i] = renderWalkPath(item.path, item.memory, snapshots, g.Edges, item.edge)
		}
		if len(prospects) > c.PathCandidates {
			order := make([]int, len(prospects))
			for i := range order {
				order[i] = i
			}
			sort.SliceStable(order, func(i, j int) bool {
				return walkLexicalScore(req.Text, documents[order[i]]) > walkLexicalScore(req.Text, documents[order[j]])
			})
			selected := make([]prospect, 0, c.PathCandidates)
			selectedDocs := make([]string, 0, c.PathCandidates)
			for _, index := range order[:c.PathCandidates] {
				selected = append(selected, prospects[index])
				selectedDocs = append(selectedDocs, documents[index])
			}
			prospects, documents = selected, selectedDocs
		}
		scores, err = score(documents)
		if err != nil {
			if softTimeout(err) {
				stop("time_budget")
				timedOut = true
				break
			}
			return memory.RecallResult{}, err
		}
		for i := range prospects {
			prospects[i].score = scores[i]
		}
		sort.SliceStable(prospects, func(i, j int) bool { return prospects[i].score > prospects[j].score })
		if len(prospects) > c.FrontierLimit {
			stop("frontier_limit")
		}
		frontier = nil
		for _, item := range prospects {
			if len(frontier) >= c.FrontierLimit {
				break
			}
			target := item.path.Nodes[len(item.path.Nodes)-1]
			if _, ok := snapshots[target]; !ok {
				if len(snapshots) >= c.NodeLimit {
					stop("node_limit")
					continue
				}
				snapshots[target] = item.memory.Clone()
				g.Nodes = append(g.Nodes, item.memory.Clone())
				state.AddedNodes++
			}
			index, ok := edgeIndexes[item.edge]
			if !ok {
				index = len(g.Edges)
				edgeIndexes[item.edge] = index
				g.Edges = append(g.Edges, item.edge)
			}
			item.path.Edges = append(item.path.Edges, index)
			item.path.Score = item.score
			item.path.Scored = true
			g.Paths = append(g.Paths, item.path)
			frontier = append(frontier, item.path)
			visited[target] = true
			candidate, ok := allowed[target.Ref]
			if !ok {
				candidate = memory.Candidate{Memory: item.memory.Clone(), RawScore: item.score, Channel: "graph-chain", Explanation: "authoritative evidence chain"}
				allowed[target.Ref] = candidate
			}
			if item.score > candidate.RawScore {
				candidate.RawScore = item.score
				allowed[target.Ref] = candidate
			}
		}
		if state.ExaminedEdges >= c.EdgeLimit {
			stop("edge_limit")
			break
		}
		if depth+1 == c.Hops && len(frontier) > 0 {
			stop("hops_limit")
		}
	}
	state.ElapsedMS = float64(time.Since(started)) / float64(time.Millisecond)
	g.Traversals = append(g.Traversals, state)
	ranked := make([]memory.Candidate, 0, len(allowed))
	for _, m := range g.Nodes {
		if item, ok := allowed[m.Ref]; ok {
			ranked = append(ranked, item)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].RawScore > ranked[j].RawScore })
	out := []memory.Candidate{}
	selected := map[memory.MemoryRef]bool{}
	for _, item := range ordered[:min(len(ordered), min(limit, c.AnchorCount))] {
		out = append(out, allowed[item.Memory.Ref])
		selected[item.Memory.Ref] = true
	}
	for _, item := range ranked {
		if len(out) >= limit {
			break
		}
		if !selected[item.Memory.Ref] {
			out = append(out, item)
			selected[item.Memory.Ref] = true
		}
	}
	return finishGraphRecall(ctx, c.Reader, p, g, out)
}

func renderWalkPath(path memory.GraphPath, target memory.Memory, snapshots map[memory.VersionedRef]memory.Memory, edges []memory.Relation, last memory.Relation) string {
	var text strings.Builder
	text.WriteString(target.Content)
	text.WriteString("\nSupporting evidence chain (associations):\n")
	for i, node := range path.Nodes[:len(path.Nodes)-1] {
		text.WriteString(snapshots[node].Content)
		text.WriteByte('\n')
		edge := last
		if i < len(path.Edges) {
			edge = edges[path.Edges[i]]
		}
		text.WriteString("Relation: ")
		text.WriteString(edge.Type)
		text.WriteString("; basis: ")
		text.WriteString(edge.Basis)
		text.WriteByte('\n')
	}
	return text.String()
}

func walkLexicalScore(query, document string) int {
	terms := map[string]bool{}
	for _, term := range strings.FieldsFunc(strings.ToLower(query), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		terms[term] = true
	}
	found := map[string]bool{}
	for _, term := range strings.FieldsFunc(strings.ToLower(document), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if terms[term] {
			found[term] = true
		}
	}
	return len(found)
}

var _ memory.GraphRetriever = (*Walk)(nil)
