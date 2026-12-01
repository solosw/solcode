package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/sqlite"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/store"
)

type graphMemoryBase func(context.Context, gomemory.RetrieveRequest) ([]gomemory.Candidate, error)

func (f graphMemoryBase) Retrieve(ctx context.Context, req gomemory.RetrieveRequest) ([]gomemory.Candidate, error) {
	return f(ctx, req)
}

func TestGomemoryGraphWalkAddsAuthorizedEvidenceAndPath(t *testing.T) {
	db, err := sqlite.Open(t.Context(), sqlite.Config{Path: filepath.Join(t.TempDir(), "graph.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	partition := gomemory.Partition{Scope: gomemory.Scope{Tenant: "solcode", Namespace: "project", OwnerType: "project", OwnerID: "graph-test"}, Layer: semanticLayer}
	seed := graphRecord(partition, "seed", "Atlas deployment overview")
	target := graphRecord(partition, "target", "Quartz recovery procedure uses replica rebuild")
	for _, record := range []gomemory.Memory{seed, target} {
		if _, err := db.Create(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	edge := store.GraphEdge{From: gomemory.VersionedRef{Ref: seed.Ref, Version: 1}, To: gomemory.VersionedRef{Ref: target.Ref, Version: 1}, Relation: store.RelationRelated, Basis: "test association", Strength: .8}
	if err := db.ReplaceGraph(t.Context(), partition, []store.GraphEdge{edge}); err != nil {
		t.Fatal(err)
	}
	base := graphMemoryBase(func(_ context.Context, req gomemory.RetrieveRequest) ([]gomemory.Candidate, error) {
		if req.Scope != partition.Scope || req.Layer != semanticLayer {
			t.Fatalf("base request lost partition: %+v", req)
		}
		return []gomemory.Candidate{{Memory: seed.Clone(), RawScore: 1, Channel: "bm25"}}, nil
	})
	walk, err := newMemoryGraphWalk(base, db, db)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &memoryRuntime{store: db, graphWalks: map[string]*retrieve.Walk{semanticLayer: walk}}
	got, err := runtime.recallGraph(t.Context(), semanticLayer, partition.Scope, "quartz recovery", 2, nil, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("graph candidate not returned: %+v", got)
	}
	var path string
	foundPath := false
	for _, item := range got {
		if item.Ref != target.Ref {
			continue
		}
		if err := json.Unmarshal(item.Attributes["graph_path"], &path); err != nil {
			t.Fatal(err)
		}
		foundPath = path == "[seed] -related-> [target]"
	}
	if !foundPath {
		t.Fatalf("graph path=%q, results=%+v", path, got)
	}
}

func TestAuthorizedGraphWalkDoesNotReturnForeignSource(t *testing.T) {
	db, err := sqlite.Open(t.Context(), sqlite.Config{Path: filepath.Join(t.TempDir(), "runtime.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	partition := gomemory.Partition{Scope: gomemory.Scope{Tenant: "solcode", Namespace: "project", OwnerType: "project", OwnerID: "graph-auth"}, Layer: semanticLayer}
	lexical, err := retrieve.NewBM25(retrieve.BM25Config{Repository: db})
	if err != nil {
		t.Fatal(err)
	}
	recent, err := retrieve.NewRepository(db)
	if err != nil {
		t.Fatal(err)
	}
	walk, err := newMemoryGraphWalk(memoryRetriever{ranked: lexical, recent: recent}, db, db)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &memoryRuntime{store: db, graphWalks: map[string]*retrieve.Walk{semanticLayer: walk}}
	seed := graphRecord(partition, "seed", "deployment overview")
	seed.Sources = []gomemory.SourceRef{{ID: "current:1", Role: "completed_turn"}}
	private := graphRecord(partition, "private", "quartz recovery details")
	private.Sources = []gomemory.SourceRef{{ID: "other:1", Role: "completed_turn"}}
	for _, record := range []gomemory.Memory{seed, private} {
		if _, err := runtime.store.Create(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	edge := store.GraphEdge{From: gomemory.VersionedRef{Ref: seed.Ref, Version: 1}, To: gomemory.VersionedRef{Ref: private.Ref, Version: 1}, Relation: store.RelationRelated, Basis: "test", Strength: 1}
	if err := runtime.store.ReplaceGraph(t.Context(), partition, []store.GraphEdge{edge}); err != nil {
		t.Fatal(err)
	}
	got, err := runtime.recallAuthorized(t.Context(), semanticLayer, partition.Scope, "quartz recovery", 4, "current", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range got {
		if item.Ref == private.Ref {
			t.Fatal("graph traversal returned cross-session memory")
		}
	}
}

func TestRebuildMemoryGraphAddsBoundedBM25Associations(t *testing.T) {
	db, err := sqlite.Open(t.Context(), sqlite.Config{Path: filepath.Join(t.TempDir(), "rebuild-graph.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	partition := gomemory.Partition{Scope: gomemory.Scope{Tenant: "solcode", Namespace: "project", OwnerType: "project", OwnerID: "graph-rebuild"}, Layer: semanticLayer}
	first := graphRecord(partition, "first", "quartz recovery with replica rebuild")
	second := graphRecord(partition, "second", "quartz recovery through replica snapshots")
	for _, record := range []gomemory.Memory{first, second} {
		if _, err := db.Create(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	runtime := &memoryRuntime{store: db}
	if err := runtime.rebuildMemoryGraph(t.Context(), partition); err != nil {
		t.Fatal(err)
	}
	edges, err := db.Neighbors(t.Context(), store.GraphQuery{Source: gomemory.VersionedRef{Ref: first.Ref, Version: 1}, Limit: 8})
	if err != nil {
		t.Fatal(err)
	}
	if len(edges) == 0 || edges[0].Relation != store.RelationRelated {
		t.Fatalf("BM25 association missing: %+v", edges)
	}
}

func graphRecord(partition gomemory.Partition, id, text string) gomemory.Memory {
	return gomemory.Memory{Ref: gomemory.MemoryRef{Partition: partition, ID: id}, Version: 1, Status: gomemory.StatusActive, Kind: gomemory.KindFact, Content: text, RecordedAt: time.Now().UTC()}
}
