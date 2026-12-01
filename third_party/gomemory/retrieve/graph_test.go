package retrieve_test

import (
	"context"
	"errors"
	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/graph"
	"github.com/solosw/gomemory/rank"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/store"
	"reflect"
	"strings"
	"testing"
	"time"
)

type graphBaseFunc func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error)

func (f graphBaseFunc) Retrieve(ctx context.Context, r memory.RetrieveRequest) ([]memory.Candidate, error) {
	return f(ctx, r)
}

type graphReaderFunc func(context.Context, store.GraphQuery) ([]store.GraphEdge, error)

func (f graphReaderFunc) Neighbors(ctx context.Context, q store.GraphQuery) ([]store.GraphEdge, error) {
	return f(ctx, q)
}
func graphVersion(m memory.Memory) memory.VersionedRef {
	return memory.VersionedRef{Ref: m.Ref, Version: m.Version}
}
func graphEdge(a, b memory.Memory) store.GraphEdge {
	return store.GraphEdge{From: graphVersion(a), To: graphVersion(b), Relation: store.RelationAdjacent, Basis: "explicit session order", Strength: 1}
}

func TestGraphExpansionBeforeRerankBoundedAndDeduplicated(t *testing.T) {
	ctx := context.Background()
	a, b, c, d := semanticRecord("a", 1), semanticRecord("b", 1), semanticRecord("c", 1), semanticRecord("d", 1)
	index := graph.NewIndex()
	p := semanticPartition()
	if err := index.ReplaceGraph(ctx, p, []store.GraphEdge{graphEdge(a, b), graphEdge(b, a), graphEdge(b, c), graphEdge(c, d)}); err != nil {
		t.Fatal(err)
	}
	records := map[memory.MemoryRef]memory.Memory{a.Ref: a, b.Ref: b, c.Ref: c, d.Ref: d}
	called := 0
	reranker := rank.RerankerFunc(func(_ context.Context, r rank.RerankRequest) (rank.RerankResult, error) {
		called++
		if len(r.Candidates) != 3 || r.Limit != 1 {
			t.Fatalf("bad bounded union: %+v", r)
		}
		seen := map[memory.MemoryRef]bool{}
		var target memory.Candidate
		for _, candidate := range r.Candidates {
			if seen[candidate.Memory.Ref] {
				t.Fatal("duplicate")
			}
			seen[candidate.Memory.Ref] = true
			if candidate.Memory.Ref == c.Ref {
				target = candidate
			}
		}
		if seen[d.Ref] || target.Memory.Ref != c.Ref {
			t.Fatal("traversal did not obey graph quota")
		}
		return rank.RerankResult{Candidates: []rank.RankedCandidate{{Candidate: target, Score: 9}}}, nil
	})
	retriever, err := retrieve.NewGraph(retrieve.GraphConfig{Base: graphBaseFunc(func(_ context.Context, r memory.RetrieveRequest) ([]memory.Candidate, error) {
		if r.Limit != 5 {
			t.Fatal("seed budget")
		}
		return []memory.Candidate{{Memory: a, Channel: "hybrid", RawScore: .5}}, nil
	}), Reader: semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) { return records[ref].Clone(), nil }), Index: index, Reranker: reranker, CandidateLimit: 5, SeedLimit: 1, NeighborLimit: 4, GraphLimit: 2, Hops: 2})
	if err != nil {
		t.Fatal(err)
	}
	req := semanticRequest()
	req.Limit = 1
	result, err := retriever.Retrieve(ctx, req)
	if err != nil || len(result) != 1 || result[0].Memory.Ref != c.Ref || called != 1 || !strings.Contains(result[0].Explanation, "adjacent") {
		t.Fatalf("result %+v %v", result, err)
	}
}

func TestGraphQuerySelectsWeakNeighborBeyondStaticLimit(t *testing.T) {
	for _, mode := range []string{"valid", "forged", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a, b, target, expired := semanticRecord("seed", 1), semanticRecord("known", 1), semanticRecord("country", 1), semanticRecord("expired", 1)
			target.Content = "Mira's home country is Canada."
			past := time.Now().Add(-time.Hour)
			expired.ExpiresAt = &past
			records := map[memory.MemoryRef]memory.Memory{a.Ref: a, b.Ref: b, target.Ref: target, expired.Ref: expired}
			edges := []store.GraphEdge{graphEdge(a, b), graphEdge(a, expired)}
			for i := 0; i < 4; i++ {
				n := semanticRecord(string(rune('c'+i)), 1)
				records[n.Ref] = n
				edges = append(edges, graphEdge(a, n))
			}
			duplicate := edges[2]
			duplicate.Relation = store.RelationSource
			edges = append(edges, duplicate)
			weak := graphEdge(a, target)
			weak.Relation = store.RelationRelated
			weak.Strength = .1
			edges = append(edges, weak)
			index := graph.NewIndex()
			if err := index.ReplaceGraph(ctx, semanticPartition(), edges); err != nil {
				t.Fatal(err)
			}
			neighborCalls, finalCalls := 0, 0
			neighborRanker := rank.RerankerFunc(func(_ context.Context, r rank.RerankRequest) (rank.RerankResult, error) {
				neighborCalls++
				if r.Query.Text != "Which country is Mira from?" || len(r.Candidates) != 5 || r.Limit != 5 {
					t.Fatalf("neighbor ranking did not receive query and distinct visible candidates: %+v", r)
				}
				if mode == "cancelled" {
					cancel()
					return rank.RerankResult{}, context.Canceled
				}
				out := []rank.RankedCandidate{}
				for _, c := range r.Candidates {
					if c.Memory.Ref == target.Ref {
						if mode == "forged" {
							c.Memory.Content = "forged"
						}
						out = append(out, rank.RankedCandidate{Candidate: c, Score: 9})
					}
				}
				for _, c := range r.Candidates {
					if c.Memory.Ref != target.Ref {
						out = append(out, rank.RankedCandidate{Candidate: c, Score: 0})
					}
				}
				return rank.RerankResult{Candidates: out}, nil
			})
			finalRanker := rank.RerankerFunc(func(_ context.Context, r rank.RerankRequest) (rank.RerankResult, error) {
				finalCalls++
				if len(r.Candidates) != 3 {
					t.Fatalf("wrong union size: %d", len(r.Candidates))
				}
				for _, c := range r.Candidates {
					if c.Memory.Ref == target.Ref {
						return rank.RerankResult{Candidates: []rank.RankedCandidate{{Candidate: c, Score: 9}}}, nil
					}
				}
				t.Fatal("weak relevant neighbor never reached final ranking")
				return rank.RerankResult{}, nil
			})
			g, err := retrieve.NewGraph(retrieve.GraphConfig{Base: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
				return []memory.Candidate{{Memory: a}, {Memory: b}}, nil
			}), Reader: semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) { return records[ref].Clone(), nil }), Index: index, Reranker: finalRanker, NeighborReranker: neighborRanker, NeighborCandidates: 10, NeighborLimit: 1, SeedLimit: 1, GraphLimit: 1})
			if err != nil {
				t.Fatal(err)
			}
			req := semanticRequest()
			req.Text = "Which country is Mira from?"
			req.Limit = 1
			result, err := g.Retrieve(ctx, req)
			if neighborCalls != 1 {
				t.Fatal("neighbor ranker not called")
			}
			switch mode {
			case "forged":
				if !errors.Is(err, memory.ErrInvalid) || finalCalls != 0 || len(result) != 0 {
					t.Fatal("forged neighbor accepted")
				}
			case "cancelled":
				if !errors.Is(err, context.Canceled) || finalCalls != 0 {
					t.Fatal("cancelled neighbors continued")
				}
			default:
				if err != nil || len(result) != 1 || result[0].Memory.Ref != target.Ref || finalCalls != 1 {
					t.Fatalf("missing selected neighbor: %+v %v", result, err)
				}
			}
		})
	}
}

func TestGraphSelectorCanChooseComplementaryEvidence(t *testing.T) {
	for _, mode := range []string{"valid", "forged", "updated"} {
		t.Run(mode, func(t *testing.T) {
			a, b, c, d, support := semanticRecord("anchor", 1), semanticRecord("b", 1), semanticRecord("c", 1), semanticRecord("d", 1), semanticRecord("support", 1)
			records := map[memory.MemoryRef]memory.Memory{a.Ref: a, b.Ref: b, c.Ref: c, d.Ref: d, support.Ref: support}
			index := graph.NewIndex()
			if err := index.ReplaceGraph(context.Background(), semanticPartition(), []store.GraphEdge{graphEdge(a, support)}); err != nil {
				t.Fatal(err)
			}
			base := []memory.Candidate{{Memory: a}, {Memory: b}, {Memory: c}, {Memory: d}}
			rr := rank.RerankerFunc(func(_ context.Context, r rank.RerankRequest) (rank.RerankResult, error) {
				if r.Limit != 5 || len(r.Candidates) != 5 {
					t.Fatal("support selection needs full ranking")
				}
				out := []rank.RankedCandidate{}
				for i, item := range r.Candidates {
					out = append(out, rank.RankedCandidate{Candidate: item, Score: float64(10 - i)})
				}
				return rank.RerankResult{Candidates: out}, nil
			})
			selector := rank.RerankerFunc(func(_ context.Context, r rank.RerankRequest) (rank.RerankResult, error) {
				if len(r.Candidates) != 4 || r.Limit != 3 {
					t.Fatal("selector received truncated evidence")
				}
				out := []rank.RankedCandidate{}
				for _, i := range []int{0, 1, 3} {
					out = append(out, rank.RankedCandidate{Candidate: r.Candidates[i], Score: r.Candidates[i].RawScore})
				}
				if mode == "forged" {
					out[0].Candidate.Memory.Content = "forged"
				}
				if mode == "updated" {
					updated := records[a.Ref]
					updated.Version++
					records[a.Ref] = updated
				}
				return rank.RerankResult{Candidates: out}, nil
			})
			g, err := retrieve.NewGraph(retrieve.GraphConfig{Base: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) { return base, nil }), Reader: semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) { return records[ref].Clone(), nil }), Index: index, Reranker: rr, Selector: selector, SelectionLimit: 3, CandidateLimit: 4, SeedLimit: 1, NeighborLimit: 1})
			if err != nil {
				t.Fatal(err)
			}
			req := semanticRequest()
			req.Limit = 3
			out, err := g.Retrieve(context.Background(), req)
			if mode == "forged" {
				if !errors.Is(err, memory.ErrInvalid) || len(out) != 0 {
					t.Fatal("forged selection accepted")
				}
				return
			}
			if mode == "updated" {
				if err != nil || len(out) != 2 || out[0].Memory.Ref != b.Ref || out[1].Memory.Ref != support.Ref {
					t.Fatal("stale selection survived slow selector")
				}
				return
			}
			expected := support.Ref
			if err != nil || len(out) != 3 || out[0].Memory.Ref != a.Ref || out[1].Memory.Ref != b.Ref || out[2].Memory.Ref != expected {
				t.Fatalf("support lost or anchor replaced: %+v %v", out, err)
			}
		})
	}
}

func TestGraphRejectsUntrustedEdgesAndSkipsUnavailableSnapshots(t *testing.T) {
	a, b := semanticRecord("a", 1), semanticRecord("b", 1)
	for _, mode := range []string{"stale-target", "expired-target", "deleted-target", "missing-target", "stale-seed", "foreign-edge", "unrelated-edge", "forged-rerank", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			edge := graphEdge(a, b)
			target := b.Clone()
			seed := a.Clone()
			if mode == "stale-target" {
				target.Version++
			}
			if mode == "deleted-target" {
				target.Status = memory.StatusDeleted
			}
			if mode == "expired-target" {
				past := time.Now().Add(-time.Hour)
				target.ExpiresAt = &past
			}
			if mode == "stale-seed" {
				seed.Version++
			}
			if mode == "foreign-edge" {
				edge.To.Ref.Partition.Scope.OwnerID = "foreign"
			}
			if mode == "unrelated-edge" {
				edge.From.Ref.ID = "x"
			}
			called := false
			reader := semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
				if ref == a.Ref {
					return seed, nil
				}
				if mode == "missing-target" {
					return memory.Memory{}, memory.ErrNotFound
				}
				return target, nil
			})
			rr := rank.RerankerFunc(func(_ context.Context, r rank.RerankRequest) (rank.RerankResult, error) {
				called = true
				if len(r.Candidates) != 1 {
					t.Fatalf("invalid edge reached ranking: %+v", r)
				}
				candidate := r.Candidates[0]
				if mode == "forged-rerank" {
					candidate.Memory.Content = "forged"
				}
				return rank.RerankResult{Candidates: []rank.RankedCandidate{{Candidate: candidate, Score: 1}}}, nil
			})
			g, err := retrieve.NewGraph(retrieve.GraphConfig{Base: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
				return []memory.Candidate{{Memory: a}}, nil
			}), Reader: reader, Index: graphReaderFunc(func(context.Context, store.GraphQuery) ([]store.GraphEdge, error) {
				if mode == "forged-rerank" {
					return nil, nil
				}
				return []store.GraphEdge{edge}, nil
			}), Reranker: rr})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "cancelled" {
				cancel()
			}
			out, err := g.Retrieve(ctx, semanticRequest())
			switch mode {
			case "foreign-edge", "unrelated-edge", "forged-rerank":
				if !errors.Is(err, memory.ErrInvalid) || len(out) != 0 {
					t.Fatalf("accepted malicious output %+v %v", out, err)
				}
			case "cancelled":
				if !errors.Is(err, context.Canceled) || called {
					t.Fatal("cancellation ignored")
				}
			case "stale-seed":
				if err != nil || len(out) != 0 || called {
					t.Fatal("stale seed survived")
				}
			default:
				if err != nil || len(out) != 1 || !reflect.DeepEqual(out[0].Memory, a) {
					t.Fatalf("bad filtered result %+v %v", out, err)
				}
			}
		})
	}
}
