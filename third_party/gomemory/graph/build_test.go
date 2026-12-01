package graph_test

import (
	"context"
	"errors"
	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/inmemory"
	"github.com/solosw/gomemory/graph"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/store"
	"reflect"
	"testing"
)

func TestBuildSourcesExplicitLinksAndContentAssociations(t *testing.T) {
	ctx := context.Background()
	repo := inmemory.New()
	p := memory.Partition{Scope: memory.Scope{Tenant: "t", Namespace: "n", OwnerType: "user", OwnerID: "alice"}, Layer: "raw"}
	makeRecord := func(id, text string) memory.Memory {
		return memory.Memory{Ref: memory.MemoryRef{Partition: p, ID: id}, Version: 1, Status: memory.StatusActive, Content: text}
	}
	a, b, c := makeRecord("a", "quasar telescope"), makeRecord("b", "quasar observation"), makeRecord("c", "unrelated lunch")
	b.Sources = []memory.SourceRef{{Memory: &a.Ref, Version: 1}}
	foreign := makeRecord("foreign", "quasar")
	foreign.Ref.Partition.Scope.OwnerID = "bob"
	for _, m := range []memory.Memory{a, b, c, foreign} {
		if _, err := repo.Create(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	lexical, err := retrieve.NewBM25(retrieve.BM25Config{Repository: repo})
	if err != nil {
		t.Fatal(err)
	}
	links := []graph.Link{{From: a.Ref, To: c.Ref, Relation: store.RelationEntity, Basis: "host entity ID: alice"}}
	edges, err := graph.Build(ctx, graph.BuildConfig{Repository: repo, Related: lexical, RelatedLimit: 1}, p, links)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, e := range edges {
		if e.From.Ref.Partition != p || e.To.Ref.Partition != p {
			t.Fatal("foreign endpoint")
		}
		kinds[e.Relation]++
	}
	if kinds[store.RelationSource] != 1 || kinds[store.RelationEntity] != 1 || kinds[store.RelationRelated] != 1 {
		t.Fatalf("unexpected edges %+v", edges)
	}
	index := graph.NewIndex()
	if err := index.ReplaceGraph(ctx, p, edges); err != nil {
		t.Fatal(err)
	}
	q := store.GraphQuery{Source: memory.VersionedRef{Ref: c.Ref, Version: 1}, Limit: 10}
	reverse, err := index.Neighbors(ctx, q)
	if err != nil || len(reverse) != 1 || reverse[0].From.Ref != a.Ref {
		t.Fatalf("reverse lookup %+v %v", reverse, err)
	}
	edges[0].Basis = "mutated"
	again, _ := index.Neighbors(ctx, q)
	if !reflect.DeepEqual(reverse, again) {
		t.Fatal("aliased edge input")
	}
	if err := index.ReplaceGraph(ctx, p, []store.GraphEdge{reverse[0], reverse[0]}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal("duplicate accepted")
	}
	again, _ = index.Neighbors(ctx, q)
	if !reflect.DeepEqual(reverse, again) {
		t.Fatal("failed replacement changed graph")
	}
	q.Source.Version = 2
	out, err := index.Neighbors(ctx, q)
	if err != nil || len(out) != 0 {
		t.Fatal("wrong version matched")
	}
	links[0].To = foreign.Ref
	if _, err := graph.Build(ctx, graph.BuildConfig{Repository: repo}, p, links); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal("cross partition link accepted")
	}
}
