package retrieve_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/graph"
	"github.com/solosw/gomemory/rank"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/store"
)

func TestGraphReturnsClosedDiscoveryPathsAndRevalidatesBridges(t *testing.T) {
	for _, mode := range []string{"valid", "updated", "expired", "deleted", "forged"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			a, b, c := semanticRecord("a", 1), semanticRecord("b", 1), semanticRecord("c", 1)
			records := map[memory.MemoryRef]memory.Memory{a.Ref: a, b.Ref: b, c.Ref: c}
			reverse := graphEdge(b, a)
			reverse.Relation, reverse.Basis = "build/depends-on", "host declared dependency"
			index := graph.NewIndex()
			if err := index.ReplaceGraph(ctx, semanticPartition(), []store.GraphEdge{reverse, graphEdge(b, c)}); err != nil {
				t.Fatal(err)
			}
			rr := rank.RerankerFunc(func(_ context.Context, r rank.RerankRequest) (rank.RerankResult, error) {
				changed := b.Clone()
				switch mode {
				case "updated":
					changed.Version++
				case "expired":
					past := time.Now().Add(-time.Hour)
					changed.ExpiresAt = &past
				case "deleted":
					changed.Status = memory.StatusDeleted
				case "forged":
					changed.Content = "not the authoritative snapshot seen during traversal"
				}
				records[b.Ref] = changed
				for _, item := range r.Candidates {
					if item.Memory.Ref == c.Ref {
						return rank.RerankResult{Candidates: []rank.RankedCandidate{{Candidate: item, Score: 9}}}, nil
					}
				}
				t.Fatal("second hop was not expanded")
				return rank.RerankResult{}, nil
			})
			g, err := retrieve.NewGraph(retrieve.GraphConfig{
				Base: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
					return []memory.Candidate{{Memory: a}}, nil
				}),
				Reader: semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) { return records[ref].Clone(), nil }),
				Index:  index, Reranker: rr, SeedLimit: 1, Hops: 2, GraphLimit: 10,
			})
			if err != nil {
				t.Fatal(err)
			}
			req := semanticRequest()
			req.Limit = 1
			result, err := g.RetrieveGraph(ctx, req)
			if mode == "forged" {
				if !errors.Is(err, memory.ErrInvalid) || result.Subgraph != nil {
					t.Fatal("forged bridge accepted", result, err)
				}
				return
			}
			if err != nil || len(result.Candidates) != 1 || result.Candidates[0].Memory.Ref != c.Ref || result.Subgraph == nil {
				t.Fatalf("bad result %+v %v", result, err)
			}
			sub := result.Subgraph
			if mode != "valid" {
				if len(sub.Nodes) != 2 || len(sub.Edges) != 0 || len(sub.Paths) != 0 || !sub.Truncated {
					t.Fatalf("obsolete bridge or dangling path survived: %+v", sub)
				}
				return
			}
			if len(sub.Nodes) != 3 || len(sub.Edges) != 2 || len(sub.Paths) != 1 {
				t.Fatalf("intermediate evidence lost: %+v", sub)
			}
			path := sub.Paths[0]
			if path.Query != req.Text || !reflect.DeepEqual(path.Nodes, []memory.VersionedRef{graphVersion(a), graphVersion(b), graphVersion(c)}) || len(path.Edges) != 2 {
				t.Fatalf("bad actual path: %+v", path)
			}
			first := sub.Edges[path.Edges[0]]
			if first.From != graphVersion(b) || first.To != graphVersion(a) || first.Type != "build/depends-on" || first.Basis != reverse.Basis {
				t.Fatal("stored orientation or open relation type lost")
			}
			state := sub.Traversals[0]
			if state.ExpandedNodes != 2 || state.AddedNodes != 2 || state.Limits.Hops != 2 || !sub.Truncated {
				t.Fatalf("bad traversal state: %+v", state)
			}
			for _, m := range sub.Nodes {
				if !reflect.DeepEqual(m, records[m.Ref]) {
					t.Fatal("raw snapshot modified")
				}
			}
			clone := sub.Clone()
			clone.Nodes[0].Content = "mutated"
			clone.Paths[0].Nodes[0].Ref.ID = "mutated"
			clone.Traversals[0].Seeds[0].Ref.ID = "mutated"
			if sub.Nodes[0].Content == "mutated" || sub.Paths[0].Nodes[0].Ref.ID == "mutated" || sub.Traversals[0].Seeds[0].Ref.ID == "mutated" {
				t.Fatal("graph is not owned by caller")
			}
		})
	}
}

func TestGraphReportsReachedExpansionLimits(t *testing.T) {
	for _, mode := range []string{"neighbors", "scan", "added"} {
		t.Run(mode, func(t *testing.T) {
			a, b, c, x := semanticRecord("a", 1), semanticRecord("b", 1), semanticRecord("c", 1), semanticRecord("x", 1)
			records := map[memory.MemoryRef]memory.Memory{a.Ref: a, b.Ref: b, c.Ref: c, x.Ref: x}
			index := graph.NewIndex()
			if err := index.ReplaceGraph(context.Background(), semanticPartition(), []store.GraphEdge{graphEdge(a, b), graphEdge(a, c)}); err != nil {
				t.Fatal(err)
			}
			config := retrieve.GraphConfig{
				Base: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
					return []memory.Candidate{{Memory: a}, {Memory: x}}, nil
				}),
				Reader: semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) { return records[ref], nil }), Index: index,
				Reranker: rank.RerankerFunc(func(_ context.Context, r rank.RerankRequest) (rank.RerankResult, error) {
					return rank.RerankResult{Candidates: []rank.RankedCandidate{{Candidate: r.Candidates[0], Score: 1}}}, nil
				}),
				CandidateLimit: 2, SeedLimit: 1, NeighborCandidates: 3, NeighborLimit: 1, GraphLimit: 5, Hops: 1,
			}
			expected := "neighbor_limit"
			if mode == "scan" {
				config.NeighborCandidates = 1
				expected = "neighbor_scan_limit"
			}
			if mode == "added" {
				config.GraphLimit = 1
				expected = "graph_limit"
			}
			g, err := retrieve.NewGraph(config)
			if err != nil {
				t.Fatal(err)
			}
			req := semanticRequest()
			req.Limit = 1
			result, err := g.RetrieveGraph(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			reasons := map[string]bool{}
			for _, reason := range result.Subgraph.StopReasons {
				reasons[reason] = true
			}
			if !result.Subgraph.Truncated || !reasons[expected] || !reasons["seed_limit"] {
				t.Fatalf("budget not explained: %+v", result.Subgraph)
			}
		})
	}
}

func TestGraphExplanationIsLocalToConcurrentCalls(t *testing.T) {
	a := semanticRecord("a", 1)
	g, err := retrieve.NewGraph(retrieve.GraphConfig{
		Base: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
			return []memory.Candidate{{Memory: a}}, nil
		}),
		Reader: semanticReaderFunc(func(context.Context, memory.MemoryRef) (memory.Memory, error) { return a.Clone(), nil }), Index: graph.NewIndex(),
		Reranker: rank.RerankerFunc(func(_ context.Context, r rank.RerankRequest) (rank.RerankResult, error) {
			return rank.RerankResult{Candidates: []rank.RankedCandidate{{Candidate: r.Candidates[0], Score: 1}}}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, text := range []string{"alpha", "beta", "gamma", "delta"} {
		wg.Add(1)
		go func(text string) {
			defer wg.Done()
			req := semanticRequest()
			req.Text = text
			result, err := g.RetrieveGraph(context.Background(), req)
			if err != nil || result.Subgraph.Paths[0].Query != text || result.Subgraph.Traversals[0].Query != text {
				t.Errorf("cross-call graph state: %+v %v", result, err)
			}
		}(text)
	}
	wg.Wait()
}
