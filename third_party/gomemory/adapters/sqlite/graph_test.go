package sqlite

import (
	"context"
	"errors"
	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
	"path/filepath"
	"testing"
)

func TestGraphMigrationPersistenceAndAtomicReplacement(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")
	s := openTest(t, path, testSpace())
	p := testPartition("alice", "raw")
	a, b := record("a", p), record("b", p)
	for _, m := range []memory.Memory{a, b} {
		if _, err := s.Create(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	// Reproduce a version-one file, including data, before reopening for migration.
	if _, err := s.db.ExecContext(ctx, "DROP TABLE gm_edges"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, path, testSpace())
	if m, err := s.Get(ctx, a.Ref); err != nil || m.Content != a.Content {
		t.Fatal("migration lost record")
	}
	edge := store.GraphEdge{From: memory.VersionedRef{Ref: a.Ref, Version: 1}, To: memory.VersionedRef{Ref: b.Ref, Version: 1}, Relation: store.RelationAdjacent, Basis: "session order", Strength: 1}
	if err := s.ReplaceGraph(ctx, p, []store.GraphEdge{edge}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, path, testSpace())
	query := store.GraphQuery{Source: edge.To, Limit: 4}
	check := func() {
		t.Helper()
		out, err := s.Neighbors(ctx, query)
		if err != nil || len(out) != 1 || out[0] != edge {
			t.Fatalf("durable graph %+v %v", out, err)
		}
	}
	check()
	stale := edge
	stale.To.Version = 2
	if err := s.ReplaceGraph(ctx, p, []store.GraphEdge{stale}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale graph accepted %v", err)
	}
	check()
	foreign := edge
	foreign.To.Ref.Partition.Scope.OwnerID = "bob"
	if err := s.ReplaceGraph(ctx, p, []store.GraphEdge{foreign}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal("foreign graph accepted")
	}
	check()
	wrong := query
	wrong.Source.Ref.Partition.Scope.OwnerID = "bob"
	if out, err := s.Neighbors(ctx, wrong); err != nil || len(out) != 0 {
		t.Fatal("partition leak")
	}
	wrong = query
	wrong.Source.Version = 2
	if out, err := s.Neighbors(ctx, wrong); err != nil || len(out) != 0 {
		t.Fatal("version leak")
	}
	if err := s.ReplaceGraph(ctx, p, nil); err != nil {
		t.Fatal(err)
	}
	if out, err := s.Neighbors(ctx, query); err != nil || len(out) != 0 {
		t.Fatal("replace did not clear graph")
	}
}
