package memory

import (
	"math"
	"time"
)

// Relation is a derived association between exact memory snapshots. Type is an
// open host-defined string. From/To preserve the stored orientation; a path may
// traverse an incident edge in reverse. Basis explains the association, not a
// logical proof, and Strength is neither relevance nor truth probability.
type Relation struct {
	From, To    VersionedRef
	Type, Basis string
	Strength    float64
}

// GraphPath records an actual discovery route. Nodes includes both endpoints;
// Edges contains indexes into Subgraph.Edges, in traversal order. A direct
// search hit has one node and no edges. Query identifies the search that found it.
type GraphPath struct {
	Query  string
	Nodes  []VersionedRef
	Edges  []int
	Rank   int     `json:",omitempty"` // Direct search position, when available.
	Score  float64 `json:",omitempty"` // Whole-path score when Scored is true.
	Scored bool    `json:",omitempty"`
}

type GraphLimits struct {
	Candidates, Seeds, NeighborCandidates, Neighbors, AddedNodes, Hops int
	Nodes, Edges, Frontier                                             int   `json:",omitempty"`
	PathCandidates                                                     int   `json:",omitempty"`
	TimeBudgetMS                                                       int64 `json:",omitempty"`
}

// GraphTraversal describes work actually performed, before final projection.
// A reached boundary means completeness cannot be claimed, even if the graph
// happens to end exactly at that boundary. Counts are not final result counts.
type GraphTraversal struct {
	Query                                    string
	Partition                                Partition
	Seeds                                    []VersionedRef
	Limits                                   GraphLimits
	ExpandedNodes, ExaminedEdges, AddedNodes int
	Truncated                                bool
	StopReasons                              []string
	ScoredPaths                              int     `json:",omitempty"`
	ElapsedMS                                float64 `json:",omitempty"`
}

// Subgraph contains authoritative snapshots for results, their discovery paths,
// and traversal seeds. Intermediate nodes can be absent from Candidates. It is
// the observed query subgraph, not the whole connected component or a proof of
// the answer. Each edge and path is closed over Nodes.
type Subgraph struct {
	Nodes       []Memory
	Edges       []Relation
	Paths       []GraphPath
	Traversals  []GraphTraversal
	Truncated   bool
	StopReasons []string
}

func (g *Subgraph) Clone() *Subgraph {
	if g == nil {
		return nil
	}
	out := *g
	out.Nodes = make([]Memory, len(g.Nodes))
	for i, m := range g.Nodes {
		out.Nodes[i] = m.Clone()
	}
	out.Edges = append([]Relation(nil), g.Edges...)
	out.Paths = make([]GraphPath, len(g.Paths))
	for i, p := range g.Paths {
		out.Paths[i] = p
		out.Paths[i].Nodes = append([]VersionedRef(nil), p.Nodes...)
		out.Paths[i].Edges = append([]int(nil), p.Edges...)
	}
	out.Traversals = make([]GraphTraversal, len(g.Traversals))
	for i, t := range g.Traversals {
		out.Traversals[i] = t
		out.Traversals[i].Seeds = append([]VersionedRef(nil), t.Seeds...)
		out.Traversals[i].StopReasons = append([]string(nil), t.StopReasons...)
	}
	out.StopReasons = append([]string(nil), g.StopReasons...)
	return &out
}

// MergeSubgraphs preserves path edge indexes and declaration order. It does not
// rank candidates. Filter and Project close the result after branch selection.
func MergeSubgraphs(a, b *Subgraph) *Subgraph {
	if a == nil {
		return b.Clone()
	}
	out := a.Clone()
	if b == nil {
		return out
	}
	offset := len(out.Edges)
	other := b.Clone()
	for i := range other.Paths {
		for j := range other.Paths[i].Edges {
			other.Paths[i].Edges[j] += offset
		}
	}
	out.Nodes = append(out.Nodes, other.Nodes...)
	out.Edges = append(out.Edges, other.Edges...)
	out.Paths = append(out.Paths, other.Paths...)
	out.Traversals = append(out.Traversals, other.Traversals...)
	out.Truncated = out.Truncated || other.Truncated
	for _, reason := range other.StopReasons {
		out.MarkTruncated(reason)
	}
	return out
}

func (g *Subgraph) MarkTruncated(reason string) {
	g.Truncated = true
	for _, existing := range g.StopReasons {
		if existing == reason {
			return
		}
	}
	g.StopReasons = append(g.StopReasons, reason)
}

// Filter protects result boundaries, including partial results from plugins.
// Store-backed retrievers must additionally re-read and compare snapshots.
func (g *Subgraph) Filter(scope Scope, layerAllowed func(string) bool) *Subgraph {
	if g == nil {
		return nil
	}
	keep := map[VersionedRef]bool{}
	filtered := false
	for _, m := range g.Nodes {
		if m.Ref.Partition.Scope == scope && m.Ref.Validate() == nil && m.Version > 0 && m.VisibleAt(time.Now()) && layerAllowed(m.Ref.Partition.Layer) {
			keep[VersionedRef{Ref: m.Ref, Version: m.Version}] = true
		} else {
			filtered = true
		}
	}
	out := g.retain(keep)
	out.Traversals = nil
	for _, t := range g.Traversals {
		if t.Partition.Scope != scope || t.Partition.Validate() != nil || !layerAllowed(t.Partition.Layer) {
			filtered = true
			continue
		}
		copy := t
		copy.Seeds = nil
		for _, seed := range t.Seeds {
			if keep[seed] {
				copy.Seeds = append(copy.Seeds, seed)
			}
		}
		copy.StopReasons = append([]string(nil), t.StopReasons...)
		out.Traversals = append(out.Traversals, copy)
	}
	if filtered {
		out.MarkTruncated("visibility_or_scope_filter")
	}
	return out
}

// Project keeps final candidates, their complete observed discovery routes and
// traversal seeds. It never invents a path for a disconnected candidate.
func (g *Subgraph) Project(candidates []Candidate) *Subgraph {
	if g == nil {
		return nil
	}
	targets := map[VersionedRef]bool{}
	keep := map[VersionedRef]bool{}
	for _, c := range candidates {
		v := VersionedRef{Ref: c.Memory.Ref, Version: c.Memory.Version}
		targets[v], keep[v] = true, true
	}
	for _, t := range g.Traversals {
		for _, v := range t.Seeds {
			keep[v] = true
		}
	}
	for _, p := range g.Paths {
		if len(p.Nodes) > 0 && targets[p.Nodes[len(p.Nodes)-1]] && g.validPath(p) {
			for _, v := range p.Nodes {
				keep[v] = true
			}
		}
	}
	out := g.retain(keep)
	paths := out.Paths[:0]
	for _, p := range out.Paths {
		if targets[p.Nodes[len(p.Nodes)-1]] {
			paths = append(paths, p)
		}
	}
	out.Paths = paths
	return out
}

func (g *Subgraph) validPath(p GraphPath) bool {
	if len(p.Nodes) == 0 || len(p.Edges) != len(p.Nodes)-1 {
		return false
	}
	for i, edge := range p.Edges {
		if edge < 0 || edge >= len(g.Edges) {
			return false
		}
		e, a, b := g.Edges[edge], p.Nodes[i], p.Nodes[i+1]
		if !((e.From == a && e.To == b) || (e.From == b && e.To == a)) {
			return false
		}
	}
	return true
}

func (g *Subgraph) retain(keep map[VersionedRef]bool) *Subgraph {
	out := &Subgraph{Truncated: g.Truncated, StopReasons: append([]string(nil), g.StopReasons...)}
	nodes := map[VersionedRef]bool{}
	for _, m := range g.Nodes {
		v := VersionedRef{Ref: m.Ref, Version: m.Version}
		if keep[v] && !nodes[v] {
			out.Nodes = append(out.Nodes, m.Clone())
			nodes[v] = true
		}
	}
	edges := map[int]int{}
	dedup := map[Relation]int{}
	for i, e := range g.Edges {
		if !nodes[e.From] || !nodes[e.To] || e.From.Ref == e.To.Ref || e.From.Ref.Partition != e.To.Ref.Partition || e.Type == "" || e.Basis == "" || math.IsNaN(e.Strength) || math.IsInf(e.Strength, 0) || e.Strength <= 0 || e.Strength > 1 {
			continue
		}
		index, ok := dedup[e]
		if !ok {
			index = len(out.Edges)
			dedup[e] = index
			out.Edges = append(out.Edges, e)
		}
		edges[i] = index
	}
	for _, p := range g.Paths {
		if !g.validPath(p) {
			continue
		}
		valid := true
		copy := p
		copy.Nodes = append([]VersionedRef(nil), p.Nodes...)
		copy.Edges = nil
		for _, v := range p.Nodes {
			if !nodes[v] {
				valid = false
			}
		}
		for _, e := range p.Edges {
			index, ok := edges[e]
			if !ok {
				valid = false
			}
			copy.Edges = append(copy.Edges, index)
		}
		if valid {
			out.Paths = append(out.Paths, copy)
		}
	}
	for _, t := range g.Traversals {
		copy := t
		copy.Seeds = nil
		for _, seed := range t.Seeds {
			if nodes[seed] {
				copy.Seeds = append(copy.Seeds, seed)
			}
		}
		copy.StopReasons = append([]string(nil), t.StopReasons...)
		out.Traversals = append(out.Traversals, copy)
	}
	return out
}
