package retrieve_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/graph"
	"github.com/solosw/gomemory/rank"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/store"
)

type walkRichBase struct{ result memory.RecallResult }

func (b walkRichBase) Retrieve(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
	return b.result.Candidates, nil
}
func (b walkRichBase) RetrieveGraph(context.Context, memory.RetrieveRequest) (memory.RecallResult, error) {
	return memory.RecallResult{Candidates: append([]memory.Candidate(nil), b.result.Candidates...), Subgraph: b.result.Subgraph.Clone()}, nil
}

func walkScores(_ context.Context, _ string, documents []string) ([]float64, error) {
	scores := make([]float64, len(documents))
	for i, text := range documents {
		scores[i] = float64(10 * strings.Count(text, "Relation:"))
	}
	return scores, nil
}
func walkConfig(t *testing.T, records []memory.Memory, edges []store.GraphEdge, base []memory.Candidate) (retrieve.WalkConfig, map[memory.MemoryRef]memory.Memory) {
	t.Helper()
	current := map[memory.MemoryRef]memory.Memory{}
	for _, m := range records {
		current[m.Ref] = m.Clone()
	}
	index := graph.NewIndex()
	if err := index.ReplaceGraph(context.Background(), semanticPartition(), edges); err != nil {
		t.Fatal(err)
	}
	return retrieve.WalkConfig{
		Base: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) { return base, nil }),
		Reader: semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
			m, ok := current[ref]
			if !ok {
				return memory.Memory{}, memory.ErrNotFound
			}
			return m.Clone(), nil
		}),
		Index: index, Scorer: rank.TextScorerFunc(walkScores), CandidateLimit: max(1, len(base)), SeedLimit: 1, FrontierLimit: 3, NeighborCandidates: 8, NodeLimit: max(12, len(records)+2), EdgeLimit: 64, Hops: 6, TimeBudget: time.Second,
	}, current
}
func walkRun(t *testing.T, c retrieve.WalkConfig, limit int) memory.RecallResult {
	t.Helper()
	w, err := retrieve.NewWalk(c)
	if err != nil {
		t.Fatal(err)
	}
	req := semanticRequest()
	req.Limit = limit
	result, err := w.RetrieveGraph(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func walkHasReason(result memory.RecallResult, reason string) bool {
	for _, value := range result.Subgraph.StopReasons {
		if value == reason {
			return true
		}
	}
	return false
}

func TestWalkCheaplyPrefiltersBeforeWholePathScoring(t *testing.T) {
	root := semanticRecord("root", 1)
	wanted := semanticRecord("wanted", 1)
	other := semanticRecord("other", 1)
	third := semanticRecord("third", 1)
	wanted.Content = "The rare target says purple quartz is required."
	other.Content = "An unrelated ordinary record."
	third.Content = "Another unrelated ordinary record."
	edges := []store.GraphEdge{graphEdge(root, other), graphEdge(root, third), graphEdge(root, wanted)}
	config, _ := walkConfig(t, []memory.Memory{root, wanted, other, third}, edges, []memory.Candidate{{Memory: root, RawScore: 100}})
	config.PathCandidates = 1
	config.FrontierLimit = 1
	config.NeighborCandidates = 3
	config.Hops = 1
	calls := 0
	config.Scorer = rank.TextScorerFunc(func(ctx context.Context, q string, documents []string) ([]float64, error) {
		calls++
		if len(documents) > 1 {
			t.Fatalf("expensive scorer received %d paths; cap is one", len(documents))
		}
		values := make([]float64, len(documents))
		for i, doc := range documents {
			if strings.Contains(doc, "purple quartz") {
				values[i] = 100
			}
		}
		return values, nil
	})
	req := semanticRequest()
	req.Text = "Which purple quartz option is required?"
	config.Base = graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		return []memory.Candidate{{Memory: root, RawScore: 100}}, nil
	})
	w, err := retrieve.NewWalk(config)
	if err != nil {
		t.Fatal(err)
	}
	req.Limit = 2
	result, err := w.RetrieveGraph(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(result.Candidates) != 2 || (result.Candidates[0].Memory.Ref != wanted.Ref && result.Candidates[1].Memory.Ref != wanted.Ref) || result.Subgraph.Traversals[0].ScoredPaths != 2 || result.Subgraph.Traversals[0].Limits.PathCandidates != 1 {
		t.Fatalf("prefilter did not keep relevant whole path within scoring cap: calls=%d result=%+v", calls, result)
	}
}

func TestWalkActuallyFollowsThreeAndFiveHopEvidenceChains(t *testing.T) {
	for _, hops := range []int{3, 5} {
		t.Run(fmt.Sprint(hops), func(t *testing.T) {
			records := []memory.Memory{}
			edges := []store.GraphEdge{}
			for i := 0; i <= hops; i++ {
				m := semanticRecord(fmt.Sprintf("step-%d", i), 1)
				m.Content = fmt.Sprintf("Original fact %d; unmodified supporting material.", i)
				records = append(records, m)
			}
			for i := 1; i < len(records); i++ {
				edge := graphEdge(records[i], records[i-1])
				edge.Relation = "build/depends-on"
				edge.Basis = fmt.Sprintf("host assertion %d", i)
				edges = append(edges, edge)
			}
			duplicate := edges[0]
			duplicate.Relation = "z/alternative-link"
			edges = append(edges, duplicate)
			config, current := walkConfig(t, records, edges, []memory.Candidate{{Memory: records[0], RawScore: 100}})
			config.Hops = hops
			sawWholeChain := false
			config.Scorer = rank.TextScorerFunc(func(ctx context.Context, q string, documents []string) ([]float64, error) {
				for _, text := range documents {
					if strings.HasPrefix(text, records[hops].Content) {
						sawWholeChain = true
						for _, m := range records {
							if !strings.Contains(text, m.Content) {
								t.Errorf("missing original chain body: %s", m.Ref.ID)
							}
						}
						for i := 1; i <= hops; i++ {
							if !strings.Contains(text, fmt.Sprintf("host assertion %d", i)) {
								t.Error("missing relation basis")
							}
						}
					}
				}
				return walkScores(ctx, q, documents)
			})
			result := walkRun(t, config, 1)
			if !sawWholeChain || len(result.Candidates) != 1 || result.Candidates[0].Memory.Ref != records[hops].Ref {
				t.Fatalf("whole-chain scoring failed to retain leaf: %+v", result)
			}
			g := result.Subgraph
			if len(g.Nodes) != hops+1 || len(g.Edges) != hops || len(g.Paths) != 1 {
				t.Fatalf("intermediate chain was lost: %+v", g)
			}
			path := g.Paths[0]
			if !path.Scored || path.Score != float64(hops*10) || len(path.Edges) != hops {
				t.Fatalf("path score/projection lost: %+v", path)
			}
			for i, node := range path.Nodes {
				if node != graphVersion(records[i]) {
					t.Fatalf("incorrect path at %d: %+v", i, path)
				}
			}
			first := g.Edges[path.Edges[0]]
			if first.From != graphVersion(records[1]) || first.To != graphVersion(records[0]) || first.Type != "build/depends-on" {
				t.Fatal("reverse traversal rewrote stored edge orientation or open type")
			}
			for _, m := range g.Nodes {
				if !reflect.DeepEqual(m, current[m.Ref]) {
					t.Fatal("derived scoring text escaped into a memory")
				}
			}
			state := g.Traversals[0]
			if state.ExpandedNodes != hops || state.AddedNodes != hops || state.ScoredPaths != hops+1 || !walkHasReason(result, "hops_limit") {
				t.Fatalf("incorrect actual traversal work: %+v", state)
			}
			clone := g.Clone()
			clone.Nodes[0].Content = "changed"
			clone.Paths[0].Nodes[0].Ref.ID = "changed"
			clone.Paths[0].Score = -1
			if g.Nodes[0].Content == "changed" || g.Paths[0].Nodes[0].Ref.ID == "changed" || g.Paths[0].Score < 0 {
				t.Fatal("returned graph aliases its clone")
			}
		})
	}
}

func TestWalkUsesRankedBaseAndFollowupFirstHitAsRoots(t *testing.T) {
	for _, followup := range []bool{false, true} {
		t.Run(fmt.Sprint(followup), func(t *testing.T) {
			ranked, follow, target := semanticRecord("ranked", 1), semanticRecord("follow", 1), semanticRecord("target", 1)
			roots := []memory.Candidate{{Memory: ranked, RawScore: 9}, {Memory: follow, RawScore: 1}}
			source := ranked
			if followup {
				source = follow
			}
			config, _ := walkConfig(t, []memory.Memory{ranked, follow, target}, []store.GraphEdge{graphEdge(source, target)}, roots)
			if followup {
				config.Base = walkRichBase{memory.RecallResult{Candidates: roots, Subgraph: &memory.Subgraph{Nodes: []memory.Memory{ranked, follow}, Paths: []memory.GraphPath{{Query: semanticRequest().Text, Rank: 1, Nodes: []memory.VersionedRef{graphVersion(ranked)}}, {Query: "missing attribute", Rank: 1, Nodes: []memory.VersionedRef{graphVersion(follow)}}}}}}
			}
			config.Hops = 1
			result := walkRun(t, config, 1)
			if len(result.Candidates) != 1 || result.Candidates[0].Memory.Ref != target.Ref || !reflect.DeepEqual(result.Subgraph.Traversals[0].Seeds, []memory.VersionedRef{graphVersion(source)}) {
				t.Fatalf("incorrect roots: %+v", result)
			}
			if !walkHasReason(result, "seed_limit") {
				t.Fatal("omitted roots were not reported")
			}
		})
	}
	root := semanticRecord("direct", 1)
	config, _ := walkConfig(t, []memory.Memory{root}, nil, []memory.Candidate{{Memory: root}})
	config.Base = walkRichBase{memory.RecallResult{Candidates: []memory.Candidate{{Memory: root}}, Subgraph: &memory.Subgraph{Nodes: []memory.Memory{root}, Paths: []memory.GraphPath{{Query: semanticRequest().Text, Rank: 7, Nodes: []memory.VersionedRef{graphVersion(root)}}}}}}
	result := walkRun(t, config, 1)
	if len(result.Subgraph.Paths) != 1 || result.Subgraph.Paths[0].Rank != 7 || !result.Subgraph.Paths[0].Scored {
		t.Fatal("direct origin rank/score lost while projecting")
	}
}

func TestWalkRescoresKnownLowRankedLeafWithoutSpendingNewNodeBudget(t *testing.T) {
	a, b, c, d := semanticRecord("a", 1), semanticRecord("b", 1), semanticRecord("c", 1), semanticRecord("d", 1)
	records := []memory.Memory{a, b, c, d}
	base := []memory.Candidate{{Memory: a, RawScore: 10}, {Memory: b, RawScore: 9}, {Memory: c, RawScore: 8}, {Memory: d, RawScore: -10}}
	config, _ := walkConfig(t, records, []store.GraphEdge{graphEdge(a, b), graphEdge(b, c), graphEdge(c, d)}, base)
	config.NodeLimit = 4
	config.AnchorCount = 1
	config.Hops = 3
	result := walkRun(t, config, 2)
	if len(result.Candidates) != 2 || result.Candidates[0].Memory.Ref != a.Ref || result.Candidates[1].Memory.Ref != d.Ref || result.Candidates[1].RawScore != 30 {
		t.Fatalf("anchor or low standalone-score endpoint was lost: %+v", result)
	}
	state := result.Subgraph.Traversals[0]
	if state.AddedNodes != 0 || state.Limits.AddedNodes != 0 || state.ExpandedNodes != 3 {
		t.Fatalf("existing pool bridges counted as new nodes or were not expanded: %+v", state)
	}
	sawDirect, sawChain := false, false
	for _, path := range result.Subgraph.Paths {
		if path.Nodes[len(path.Nodes)-1] != graphVersion(d) {
			continue
		}
		if len(path.Edges) == 0 {
			sawDirect = path.Rank == 4 && path.Score == 0 && path.Scored
		}
		if len(path.Edges) == 3 {
			sawChain = path.Score == 30 && path.Scored
		}
	}
	if !sawDirect || !sawChain {
		t.Fatal("direct low score and complete-chain score were not independently preserved")
	}
}

func TestWalkEnforcesTraversalBudgetsAndDeduplicatesCycles(t *testing.T) {
	a, b, c, d := semanticRecord("a", 1), semanticRecord("b", 1), semanticRecord("c", 1), semanticRecord("d", 1)
	for _, mode := range []string{"nodes", "edges", "frontier", "hops", "cycle"} {
		t.Run(mode, func(t *testing.T) {
			edges := []store.GraphEdge{graphEdge(a, b), graphEdge(b, c), graphEdge(c, d)}
			if mode == "frontier" {
				edges = []store.GraphEdge{graphEdge(a, b), graphEdge(a, c), graphEdge(a, d)}
			}
			if mode == "cycle" {
				edges = append(edges, graphEdge(c, a))
			}
			config, _ := walkConfig(t, []memory.Memory{a, b, c, d}, edges, []memory.Candidate{{Memory: a}})
			expected := ""
			switch mode {
			case "nodes":
				config.NodeLimit = 2
				expected = "node_limit"
			case "edges":
				config.EdgeLimit = 1
				expected = "edge_limit"
			case "frontier":
				config.FrontierLimit = 1
				expected = "frontier_limit"
			case "hops":
				config.Hops = 2
				expected = "hops_limit"
			}
			result := walkRun(t, config, 1)
			state := result.Subgraph.Traversals[0]
			if expected != "" && (!walkHasReason(result, expected) || !state.Truncated) {
				t.Fatalf("budget reached without explanation: %+v", state)
			}
			if state.AddedNodes > config.NodeLimit-1 || state.ExaminedEdges > config.EdgeLimit || len(result.Subgraph.Nodes) > config.NodeLimit {
				t.Fatalf("budget exceeded: %+v", state)
			}
			switch mode {
			case "nodes":
				if state.AddedNodes != 1 {
					t.Fatal(state)
				}
			case "edges":
				if state.ExaminedEdges != 1 || state.ExpandedNodes != 1 {
					t.Fatal(state)
				}
			case "frontier":
				if state.AddedNodes != 1 {
					t.Fatal(state)
				}
			case "hops":
				if state.ExpandedNodes != 2 || state.AddedNodes != 2 {
					t.Fatal(state)
				}
			case "cycle":
				if state.AddedNodes != 3 || state.ExpandedNodes != 4 {
					t.Fatalf("cycle revisited nodes: %+v", state)
				}
			}
			for _, path := range result.Subgraph.Paths {
				seen := map[memory.VersionedRef]bool{}
				for _, node := range path.Nodes {
					if seen[node] {
						t.Fatal("path contains a cycle")
					}
					seen[node] = true
				}
			}
		})
	}
}

func TestWalkRejectsInvalidSnapshotsEdgesAndScores(t *testing.T) {
	for _, mode := range []string{"forged-seed", "foreign-seed", "stale-target", "expired-target", "deleted-target", "missing-target", "foreign-edge", "unrelated-edge", "oversized-index", "score-count", "score-nan", "score-infinity"} {
		t.Run(mode, func(t *testing.T) {
			a, b, x := semanticRecord("a", 1), semanticRecord("b", 1), semanticRecord("x", 1)
			config, current := walkConfig(t, []memory.Memory{a, b, x}, []store.GraphEdge{graphEdge(a, b)}, []memory.Candidate{{Memory: a}})
			invalid := true
			switch mode {
			case "forged-seed":
				bad := a.Clone()
				bad.Content = "forged"
				config.Base = graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
					return []memory.Candidate{{Memory: bad}}, nil
				})
			case "foreign-seed":
				bad := a.Clone()
				bad.Ref.Partition.Scope.Namespace = "foreign"
				config.Base = graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
					return []memory.Candidate{{Memory: bad}}, nil
				})
			case "stale-target":
				changed := b.Clone()
				changed.Version++
				current[b.Ref] = changed
				invalid = false
			case "expired-target":
				changed := b.Clone()
				past := time.Now().Add(-time.Hour)
				changed.ExpiresAt = &past
				current[b.Ref] = changed
				invalid = false
			case "deleted-target":
				changed := b.Clone()
				changed.Status = memory.StatusDeleted
				current[b.Ref] = changed
				invalid = false
			case "missing-target":
				delete(current, b.Ref)
				invalid = false
			case "foreign-edge":
				bad := b.Clone()
				bad.Ref.Partition.Scope.OwnerID = "other"
				edge := graphEdge(a, bad)
				config.Index = graphReaderFunc(func(context.Context, store.GraphQuery) ([]store.GraphEdge, error) {
					return []store.GraphEdge{edge}, nil
				})
			case "unrelated-edge":
				edge := graphEdge(b, x)
				config.Index = graphReaderFunc(func(context.Context, store.GraphQuery) ([]store.GraphEdge, error) {
					return []store.GraphEdge{edge}, nil
				})
			case "oversized-index":
				config.Index = graphReaderFunc(func(_ context.Context, q store.GraphQuery) ([]store.GraphEdge, error) {
					edges := make([]store.GraphEdge, q.Limit+1)
					for i := range edges {
						edges[i] = graphEdge(a, b)
					}
					return edges, nil
				})
			case "score-count":
				config.Scorer = rank.TextScorerFunc(func(context.Context, string, []string) ([]float64, error) { return nil, nil })
			case "score-nan":
				config.Scorer = rank.TextScorerFunc(func(context.Context, string, []string) ([]float64, error) { return []float64{math.NaN()}, nil })
			case "score-infinity":
				config.Scorer = rank.TextScorerFunc(func(context.Context, string, []string) ([]float64, error) { return []float64{math.Inf(1)}, nil })
			}
			w, err := retrieve.NewWalk(config)
			if err != nil {
				t.Fatal(err)
			}
			req := semanticRequest()
			req.Limit = 1
			result, err := w.RetrieveGraph(context.Background(), req)
			if invalid {
				if !errors.Is(err, memory.ErrInvalid) || result.Subgraph != nil {
					t.Fatalf("invalid input accepted: %+v %v", result, err)
				}
				return
			}
			if err != nil || len(result.Candidates) != 1 || result.Candidates[0].Memory.Ref != a.Ref || len(result.Subgraph.Edges) != 0 {
				t.Fatalf("stale target accepted: %+v %v", result, err)
			}
		})
	}
}

func TestWalkRevalidatesBridgeAfterWholeChainScoring(t *testing.T) {
	for _, mode := range []string{"updated", "expired", "deleted", "forged"} {
		t.Run(mode, func(t *testing.T) {
			a, b, c := semanticRecord("a", 1), semanticRecord("b", 1), semanticRecord("c", 1)
			config, current := walkConfig(t, []memory.Memory{a, b, c}, []store.GraphEdge{graphEdge(a, b), graphEdge(b, c)}, []memory.Candidate{{Memory: a}})
			config.Hops = 2
			config.Scorer = rank.TextScorerFunc(func(ctx context.Context, q string, documents []string) ([]float64, error) {
				for _, text := range documents {
					if strings.HasPrefix(text, c.Content+"\nSupporting") {
						m := b.Clone()
						switch mode {
						case "updated":
							m.Version++
						case "expired":
							past := time.Now().Add(-time.Hour)
							m.ExpiresAt = &past
						case "deleted":
							m.Status = memory.StatusDeleted
						case "forged":
							m.Content = "replaced without new version"
						}
						current[b.Ref] = m
					}
				}
				return walkScores(ctx, q, documents)
			})
			w, err := retrieve.NewWalk(config)
			if err != nil {
				t.Fatal(err)
			}
			req := semanticRequest()
			req.Limit = 1
			result, err := w.RetrieveGraph(context.Background(), req)
			if mode == "forged" {
				if !errors.Is(err, memory.ErrInvalid) {
					t.Fatalf("forged bridge accepted: %+v %v", result, err)
				}
				return
			}
			if err != nil || len(result.Candidates) != 1 || result.Candidates[0].Memory.Ref != c.Ref || len(result.Subgraph.Paths) != 0 || len(result.Subgraph.Edges) != 0 || !walkHasReason(result, "records_changed") {
				t.Fatalf("invalid bridge survived: %+v %v", result, err)
			}
		})
	}
}

func TestWalkTimeBudgetReturnsPartialButParentCancellationFails(t *testing.T) {
	for _, parentCancelled := range []bool{false, true} {
		t.Run(fmt.Sprint(parentCancelled), func(t *testing.T) {
			a, b := semanticRecord("a", 1), semanticRecord("b", 1)
			config, _ := walkConfig(t, []memory.Memory{a, b}, []store.GraphEdge{graphEdge(a, b)}, []memory.Candidate{{Memory: a}})
			config.TimeBudget = 10 * time.Millisecond
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			config.Scorer = rank.TextScorerFunc(func(ctx context.Context, q string, documents []string) ([]float64, error) {
				calls++
				if calls == 1 {
					return walkScores(ctx, q, documents)
				}
				if parentCancelled {
					cancel()
				}
				<-ctx.Done()
				return nil, ctx.Err()
			})
			w, err := retrieve.NewWalk(config)
			if err != nil {
				t.Fatal(err)
			}
			req := semanticRequest()
			req.Limit = 1
			result, err := w.RetrieveGraph(parent, req)
			if parentCancelled {
				if !errors.Is(err, context.Canceled) || result.Subgraph != nil {
					t.Fatalf("parent cancellation swallowed: %+v %v", result, err)
				}
				return
			}
			if err != nil || len(result.Candidates) != 1 || result.Candidates[0].Memory.Ref != a.Ref || !walkHasReason(result, "time_budget") || result.Subgraph.Traversals[0].AddedNodes != 0 || result.Subgraph.Traversals[0].ExpandedNodes != 1 {
				t.Fatalf("partial result/time budget incorrect: %+v %v", result, err)
			}
		})
	}
}

func TestWalkConcurrentQueriesKeepOwnedGraphs(t *testing.T) {
	a, b, x, y := semanticRecord("a", 1), semanticRecord("b", 1), semanticRecord("x", 1), semanticRecord("y", 1)
	config, _ := walkConfig(t, []memory.Memory{a, b, x, y}, []store.GraphEdge{graphEdge(a, b), graphEdge(x, y)}, []memory.Candidate{{Memory: a}})
	config.Base = graphBaseFunc(func(_ context.Context, req memory.RetrieveRequest) ([]memory.Candidate, error) {
		if req.Text == "other" {
			return []memory.Candidate{{Memory: x}}, nil
		}
		return []memory.Candidate{{Memory: a}}, nil
	})
	w, err := retrieve.NewWalk(config)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := semanticRequest()
			req.Limit = 1
			target := b
			root := a
			if i%2 == 1 {
				req.Text = "other"
				target = y
				root = x
			}
			result, e := w.RetrieveGraph(context.Background(), req)
			if e != nil || len(result.Candidates) != 1 || result.Candidates[0].Memory.Ref != target.Ref {
				t.Errorf("mixed query result: %+v %v", result, e)
				return
			}
			if len(result.Subgraph.Paths) != 1 || result.Subgraph.Paths[0].Query != req.Text || result.Subgraph.Paths[0].Nodes[0] != graphVersion(root) {
				t.Error("query graph leaked between calls")
			}
			result.Subgraph.Nodes[0].Content = "caller change"
		}(i)
	}
	wg.Wait()
}
