package retrieve

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

type graphTrace struct {
	data      *memory.Subgraph
	snapshots map[memory.VersionedRef]memory.Memory
}

func newGraphTrace(req memory.RetrieveRequest, c GraphConfig) *graphTrace {
	if req.Limit == 0 {
		req.Limit = memory.DefaultRecallLimit
	}
	return &graphTrace{
		data:      &memory.Subgraph{Traversals: []memory.GraphTraversal{{Query: req.Text, Partition: memory.Partition{Scope: req.Scope, Layer: req.Layer}, Limits: memory.GraphLimits{Candidates: max(req.Limit, c.CandidateLimit), Seeds: c.SeedLimit, NeighborCandidates: c.NeighborCandidates, Neighbors: c.NeighborLimit, AddedNodes: c.GraphLimit, Hops: c.Hops}}}},
		snapshots: map[memory.VersionedRef]memory.Memory{},
	}
}

func (t *graphTrace) observe(m memory.Memory) error {
	v := memory.VersionedRef{Ref: m.Ref, Version: m.Version}
	if old, ok := t.snapshots[v]; ok {
		if !reflect.DeepEqual(old, m) {
			return fmt.Errorf("%w: graph snapshot changed without a version change", memory.ErrInvalid)
		}
		return nil
	}
	t.snapshots[v] = m.Clone()
	t.data.Nodes = append(t.data.Nodes, m.Clone())
	return nil
}

func (t *graphTrace) stop(reason string) {
	t.data.MarkTruncated(reason)
	state := &t.data.Traversals[0]
	state.Truncated = true
	for _, previous := range state.StopReasons {
		if previous == reason {
			return
		}
	}
	state.StopReasons = append(state.StopReasons, reason)
}

func (t *graphTrace) edge(e store.GraphEdge) int {
	index := len(t.data.Edges)
	t.data.Edges = append(t.data.Edges, memory.Relation{From: e.From, To: e.To, Type: e.Relation, Basis: e.Basis, Strength: e.Strength})
	return index
}

func extendGraphPath(parent memory.GraphPath, edge int, target memory.VersionedRef) memory.GraphPath {
	return memory.GraphPath{Query: parent.Query, Nodes: append(append([]memory.VersionedRef(nil), parent.Nodes...), target), Edges: append(append([]int(nil), parent.Edges...), edge)}
}

// Revalidate intermediate snapshots too: a valid final document cannot keep a
// dangling route through an expired, deleted or superseded bridge.
func rehydrateSubgraph(ctx context.Context, reader store.Reader, p memory.Partition, graph *memory.Subgraph) (*memory.Subgraph, error) {
	if graph == nil {
		return nil, nil
	}
	out := graph.Clone()
	out.Nodes = nil
	seen := map[memory.MemoryRef]memory.Memory{}
	for _, m := range graph.Nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if m.Ref.Partition != p || m.Ref.Validate() != nil || m.Version == 0 {
			return nil, fmt.Errorf("%w: invalid subgraph snapshot", memory.ErrInvalid)
		}
		if previous, ok := seen[m.Ref]; ok {
			if !reflect.DeepEqual(previous, m) {
				return nil, fmt.Errorf("%w: conflicting subgraph snapshots", memory.ErrInvalid)
			}
			continue
		}
		seen[m.Ref] = m
		current, err := reader.Get(ctx, m.Ref)
		if errors.Is(err, memory.ErrNotFound) {
			out.MarkTruncated("records_changed")
			continue
		}
		if err != nil {
			return nil, err
		}
		if current.Version != m.Version || !current.VisibleAt(time.Now()) {
			out.MarkTruncated("records_changed")
			continue
		}
		if !reflect.DeepEqual(current, m) {
			return nil, fmt.Errorf("%w: subgraph differs from authoritative record", memory.ErrInvalid)
		}
		out.Nodes = append(out.Nodes, current.Clone())
	}
	return out.Filter(p.Scope, func(layer string) bool { return layer == p.Layer }), ctx.Err()
}

func finishGraphRecall(ctx context.Context, reader store.Reader, p memory.Partition, graph *memory.Subgraph, candidates []memory.Candidate) (memory.RecallResult, error) {
	graph, err := rehydrateSubgraph(ctx, reader, p, graph.Project(candidates))
	if err != nil {
		return memory.RecallResult{}, err
	}
	visible := map[memory.VersionedRef]bool{}
	for _, node := range graph.Nodes {
		visible[memory.VersionedRef{Ref: node.Ref, Version: node.Version}] = true
	}
	out := make([]memory.Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		if visible[memory.VersionedRef{Ref: candidate.Memory.Ref, Version: candidate.Memory.Version}] {
			out = append(out, candidate)
		}
	}
	return memory.RecallResult{Candidates: out, Subgraph: graph.Project(out)}, ctx.Err()
}

func searchSubgraph(query string, candidates []memory.Candidate) *memory.Subgraph {
	graph := &memory.Subgraph{}
	for i, c := range candidates {
		graph.Nodes = append(graph.Nodes, c.Memory.Clone())
		graph.Paths = append(graph.Paths, memory.GraphPath{Query: query, Rank: i + 1, Nodes: []memory.VersionedRef{{Ref: c.Memory.Ref, Version: c.Memory.Version}}})
	}
	return graph
}
