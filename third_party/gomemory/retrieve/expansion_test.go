package retrieve_test

import (
	"context"
	"errors"
	"fmt"
	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/retrieve"
	"reflect"
	"strings"
	"testing"
)

func TestExpansionFindsMissingAttributeAndPreservesOriginalEvidence(t *testing.T) {
	a, b, c, d, target := semanticRecord("a", 1), semanticRecord("b", 1), semanticRecord("c", 1), semanticRecord("d", 1), semanticRecord("country", 1)
	a.Content = "Mira moved from her home country."
	target.Content = "Her home country is Canada."
	records := map[memory.MemoryRef]memory.Memory{a.Ref: a, b.Ref: b, c.Ref: c, d.Ref: d, target.Ref: target}
	base := []memory.Candidate{{Memory: a, RawScore: 4}, {Memory: b, RawScore: 3}, {Memory: c, RawScore: 2}, {Memory: d, RawScore: 1}}
	searches := 0
	e, err := retrieve.NewExpansion(retrieve.ExpansionConfig{
		Base: graphBaseFunc(func(_ context.Context, r memory.RetrieveRequest) ([]memory.Candidate, error) {
			if r.Limit != 4 {
				t.Fatal("base budget")
			}
			return base, nil
		}),
		Search: graphBaseFunc(func(_ context.Context, r memory.RetrieveRequest) ([]memory.Candidate, error) {
			searches++
			if r.Text != "Mira home country" || r.Scope != a.Ref.Partition.Scope || r.Layer != a.Ref.Partition.Layer || r.Limit != 3 {
				t.Fatal("followup changed boundary or budget")
			}
			return []memory.Candidate{{Memory: target, RawScore: 9}, {Memory: a, RawScore: 8}}, nil
		}),
		Reader: semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) { return records[ref].Clone(), nil }),
		Plan: func(_ context.Context, q memory.Query, seeds []memory.Candidate) ([]string, error) {
			if len(seeds) != 3 || q.Limit != 3 {
				t.Fatal("planner budget")
			}
			seeds[0].Memory.Content = "tampered"
			return []string{"Mira home country", " MIRA HOME COUNTRY "}, nil
		},
		CandidateLimit: 4, FollowupLimit: 2, SeedLimit: 3, MaxQueries: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := semanticRequest()
	req.Limit = 3
	result, err := e.RetrieveGraph(context.Background(), req)
	out := result.Candidates
	if err == nil {
		foundOrigin := false
		for _, path := range result.Subgraph.Paths {
			if path.Nodes[len(path.Nodes)-1] == graphVersion(target) && path.Query == "Mira home country" && len(path.Edges) == 0 {
				foundOrigin = true
			}
		}
		if !foundOrigin {
			t.Fatal("followup origin missing or invented graph edge")
		}
	}
	if err != nil || len(out) != 3 || searches != 1 {
		t.Fatalf("bad expansion: %+v %v calls=%d", out, err, searches)
	}
	found := map[memory.MemoryRef]bool{}
	for _, item := range out {
		found[item.Memory.Ref] = true
		if !reflect.DeepEqual(item.Memory, records[item.Memory.Ref]) {
			t.Fatal("snapshot changed")
		}
	}
	if !found[a.Ref] || !found[b.Ref] || !found[target.Ref] {
		t.Fatal("original evidence or missing attribute dropped")
	}
	if a.Content != base[0].Memory.Content {
		t.Fatal("planner mutated source")
	}
}

func TestExpansionNoFollowupKeepsOriginalRanking(t *testing.T) {
	a, b := semanticRecord("a", 1), semanticRecord("b", 1)
	e, _ := retrieve.NewExpansion(retrieve.ExpansionConfig{Base: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		return []memory.Candidate{{Memory: a, RawScore: 2}, {Memory: b, RawScore: 1}}, nil
	}), Search: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
		t.Fatal("unnecessary search")
		return nil, nil
	}), Reader: semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		if ref == a.Ref {
			return a, nil
		}
		return b, nil
	}), Plan: func(context.Context, memory.Query, []memory.Candidate) ([]string, error) { return nil, nil }})
	req := semanticRequest()
	req.Limit = 1
	out, err := e.Retrieve(context.Background(), req)
	if err != nil || len(out) != 1 || out[0].Memory.Ref != a.Ref || out[0].RawScore != 2 {
		t.Fatalf("no-op planning changed ranking: %+v %v", out, err)
	}
}

func TestExpansionRedundantFollowupsPreserveEvidence(t *testing.T) {
	for _, shared := range []bool{true, false} {
		t.Run(fmt.Sprint(shared), func(t *testing.T) {
			records := map[memory.MemoryRef]memory.Memory{}
			base := []memory.Candidate{}
			for i, id := range []string{"a", "b", "c", "d"} {
				m := semanticRecord(id, 1)
				records[m.Ref] = m
				base = append(base, memory.Candidate{Memory: m, RawScore: float64(4 - i)})
			}
			target := semanticRecord("target", 1)
			records[target.Ref] = target
			e, _ := retrieve.NewExpansion(retrieve.ExpansionConfig{Base: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) { return base, nil }), Search: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
				if shared {
					return []memory.Candidate{base[0], base[3]}, nil
				}
				return []memory.Candidate{{Memory: target}, base[3]}, nil
			}), Reader: semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) { return records[ref].Clone(), nil }), Plan: func(context.Context, memory.Query, []memory.Candidate) ([]string, error) {
				return []string{"missing one", "missing two"}, nil
			}})
			req := semanticRequest()
			req.Limit = 4
			out, err := e.Retrieve(context.Background(), req)
			if err != nil || len(out) != 4 {
				t.Fatal(out, err)
			}
			if shared {
				for i, item := range out {
					if item.Memory.Ref != base[i].Memory.Ref || item.RawScore != base[i].RawScore {
						t.Fatal("redundant followup changed original ranking")
					}
				}
			} else {
				found := map[memory.MemoryRef]bool{}
				for _, item := range out {
					found[item.Memory.Ref] = true
				}
				if !found[base[2].Memory.Ref] || !found[target.Ref] || found[base[3].Memory.Ref] {
					t.Fatal("duplicate novel first result consumed two slots")
				}
			}
		})
	}
}

func TestExpansionRejectsInvalidPlansAndSnapshots(t *testing.T) {
	for _, mode := range []string{"too-many", "long-query", "foreign", "forged", "conflict", "cancelled", "updated"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a, b, c := semanticRecord("a", 1), semanticRecord("b", 1), semanticRecord("c", 1)
			records := map[memory.MemoryRef]memory.Memory{a.Ref: a, b.Ref: b, c.Ref: c}
			e, _ := retrieve.NewExpansion(retrieve.ExpansionConfig{Base: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
				return []memory.Candidate{{Memory: a}, {Memory: b}}, nil
			}), Search: graphBaseFunc(func(context.Context, memory.RetrieveRequest) ([]memory.Candidate, error) {
				candidate := c.Clone()
				if mode == "foreign" {
					candidate.Ref.Partition.Scope.OwnerID = "foreign"
				}
				if mode == "forged" {
					candidate.Content = "forged"
				}
				if mode == "conflict" {
					candidate = a.Clone()
					candidate.Version++
					records[a.Ref] = candidate
				}
				return []memory.Candidate{{Memory: candidate}}, nil
			}), Reader: semanticReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
				m, ok := records[ref]
				if !ok {
					return memory.Memory{}, memory.ErrNotFound
				}
				return m.Clone(), nil
			}), Plan: func(context.Context, memory.Query, []memory.Candidate) ([]string, error) {
				switch mode {
				case "too-many":
					return []string{"one", "two", "three"}, nil
				case "long-query":
					return []string{strings.Repeat("x", 513)}, nil
				case "cancelled":
					cancel()
				case "updated":
					a.Version++
					records[a.Ref] = a
					return nil, nil
				}
				return []string{"missing attribute"}, nil
			}})
			req := semanticRequest()
			req.Limit = 2
			out, err := e.Retrieve(ctx, req)
			if mode == "updated" {
				if err != nil || len(out) != 1 || out[0].Memory.Ref != b.Ref {
					t.Fatal("stale final evidence survived")
				}
				return
			}
			if mode == "cancelled" {
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, memory.ErrInvalid) || len(out) != 0 {
				t.Fatalf("accepted invalid expansion: %+v %v", out, err)
			}
		})
	}
}
