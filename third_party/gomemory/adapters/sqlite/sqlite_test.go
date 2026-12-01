package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/store"
)

func testSpace() embedding.Space {
	return embedding.Space{ID: "test:revision:2:cosine", Dimensions: 2, Metric: embedding.MetricCosine}
}
func testPartition(owner, layer string) memory.Partition {
	return memory.Partition{Scope: memory.Scope{Tenant: "tenant", Namespace: "tests", OwnerType: "user", OwnerID: owner}, Layer: layer}
}
func openTest(t *testing.T, path string, space embedding.Space) *Store {
	t.Helper()
	s, err := Open(context.Background(), Config{Path: path, Space: space})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}
func record(id string, p memory.Partition) memory.Memory {
	return memory.Memory{Ref: memory.MemoryRef{Partition: p, ID: id}, Version: 1, Status: memory.StatusActive, Kind: memory.KindRaw, Content: id, RecordedAt: time.Now().UTC()}
}
func changeSet(r memory.Memory, kind memory.ChangeKind) memory.ChangeSet {
	change := memory.Change{Ref: r.Ref, ExpectedVersion: r.Version, Kind: kind}
	if kind == memory.ChangeReplace {
		change.Draft = &memory.Draft{Kind: memory.KindFact, Content: "changed"}
	}
	return memory.ChangeSet{OperationID: "op", Partition: r.Ref.Partition, Changes: []memory.Change{change}}
}
func indexBatch(ref memory.MemoryRef, version uint64, action store.IndexAction, vector []float32) store.VectorBatch {
	return store.VectorBatch{OperationID: "index", Partition: ref.Partition, Space: testSpace(), Changes: []store.VectorChange{{Snapshot: memory.VersionedRef{Ref: ref, Version: version}, Action: action, Vector: vector}}}
}

func TestDurableRecordsSummaryAndVectorWatermarks(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "private", "mem ?#.db")
	s := openTest(t, path, testSpace())
	p := testPartition("alice", "summaries")
	source := record("source", testPartition("alice", "facts"))
	if _, err := s.Create(ctx, source); err != nil {
		t.Fatal(err)
	}
	expiry := time.Now().UTC().Add(time.Hour)
	start := expiry.Add(-time.Hour)
	end := expiry.Add(time.Hour)
	summary := record("summary", p)
	summary.Kind = memory.KindSummary
	summary.Content = "A durable summary"
	summary.Attributes = map[string]json.RawMessage{"labels": json.RawMessage(`["summary","test"]`)}
	summary.ExpiresAt = &expiry
	summary.ValidFrom = &start
	summary.ValidUntil = &end
	summary.Sources = []memory.SourceRef{{Memory: &source.Ref, Version: 1, Role: "user"}}
	summary.Supersedes = []memory.MemoryRef{source.Ref}
	saved, err := s.Create(ctx, summary)
	if err != nil {
		t.Fatal(err)
	}
	expected := saved.Clone()
	saved.Attributes["labels"][0] = 'x'
	summary.Sources[0].Memory.ID = "mutated"
	if _, err = s.ApplyVectors(ctx, indexBatch(expected.Ref, 1, store.IndexUpsert, []float32{1, 0})); err != nil {
		t.Fatal(err)
	}
	deleted := memory.MemoryRef{Partition: p, ID: "deleted"}
	if _, err = s.ApplyVectors(ctx, indexBatch(deleted, 3, store.IndexRemove, nil)); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, path, testSpace())
	actual, err := s.Get(ctx, expected.Ref)
	if err != nil || !reflect.DeepEqual(actual, expected) {
		t.Fatalf("record did not survive reopen: %+v, %v", actual, err)
	}
	result, err := s.SearchVector(ctx, store.VectorQuery{Partition: p, Space: testSpace(), Vector: []float32{1, 0}, Limit: 10})
	if err != nil || len(result.Hits) != 1 || result.Hits[0].Snapshot.Ref != expected.Ref {
		t.Fatalf("vector recovery failed: %+v, %v", result, err)
	}
	outcome, err := s.ApplyVectors(ctx, indexBatch(deleted, 2, store.IndexUpsert, []float32{1, 0}))
	if !errors.Is(err, store.ErrConflict) || outcome.Outcomes[0].Status != store.IndexStale {
		t.Fatalf("deleted index revived: %+v, %v", outcome, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("database permissions: %v", info.Mode())
	}
	dir, _ := os.Stat(filepath.Dir(path))
	if dir.Mode().Perm() != 0700 {
		t.Fatalf("directory permissions: %v", dir.Mode())
	}
}

func TestIsolationOrderingAndRecordCopies(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(t.TempDir(), "memory.db"), testSpace())
	p := testPartition("alice", "facts")
	when := time.Now().UTC()
	records := []memory.Memory{record("b", p), record("a", p), record("foreign", testPartition("bob", "facts")), record("other-layer", testPartition("alice", "summaries"))}
	for _, r := range records {
		r.RecordedAt = when
		if _, err := s.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApplyVectors(ctx, indexBatch(r.Ref, 1, store.IndexUpsert, []float32{1, 0})); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.List(ctx, p)
	if err != nil || len(all) != 2 || all[0].Ref.ID != "a" || all[1].Ref.ID != "b" {
		t.Fatalf("partition/list order: %+v %v", all, err)
	}
	all[0].Content = "mutated"
	again, err := s.Get(ctx, all[0].Ref)
	if err != nil || again.Content == "mutated" {
		t.Fatal("list alias")
	}
	if _, err = s.Create(ctx, records[0]); !errors.Is(err, memory.ErrAlreadyExists) {
		t.Fatalf("duplicate create: %v", err)
	}
	absent := records[0].Ref
	absent.Partition.Scope.Namespace = "other"
	if _, err = s.Get(ctx, absent); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("namespace leak: %v", err)
	}
	result, err := s.SearchVector(ctx, store.VectorQuery{Partition: p, Space: testSpace(), Vector: []float32{1, 0}, Limit: 10})
	if err != nil || len(result.Hits) != 2 || result.Hits[0].Snapshot.Ref.ID != "a" {
		t.Fatalf("search leak/order: %+v %v", result, err)
	}
	wrong := testSpace()
	wrong.ID = "wrong"
	if _, err = s.SearchVector(ctx, store.VectorQuery{Partition: p, Space: wrong, Vector: []float32{1, 0}, Limit: 10}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("foreign space accepted: %v", err)
	}
}

func TestAtomicSourceAndTargetPreconditions(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(t.TempDir(), "memory.db"), testSpace())
	p := testPartition("alice", "facts")
	first, second := record("first", p), record("second", p)
	for _, r := range []memory.Memory{first, second} {
		if _, err := s.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	set := changeSet(first, memory.ChangeReplace)
	set.Changes = append(set.Changes, memory.Change{Ref: second.Ref, Kind: memory.ChangeForget, ExpectedVersion: 2})
	result, err := s.Commit(ctx, set)
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected atomic conflict: %+v %v", result, err)
	}
	if err := result.ValidateFor(set); err != nil {
		t.Fatal(err)
	}
	for _, outcome := range result.Outcomes {
		if outcome.Status != store.CommitRejected {
			t.Fatalf("partial atomic mutation: %+v", result)
		}
	}
	current, _ := s.Get(ctx, first.Ref)
	if current.Version != 1 {
		t.Fatal("first write survived atomic failure")
	}
	source := record("source", testPartition("alice", "raw"))
	if _, err := s.Create(ctx, source); err != nil {
		t.Fatal(err)
	}
	set = changeSet(first, memory.ChangeReplace)
	set.Preconditions = []memory.VersionedRef{{Ref: source.Ref, Version: 2}}
	if _, err = s.CommitAtomic(ctx, set); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("source CAS ignored: %v", err)
	}
	set.Preconditions[0].Version = 1
	set.Changes[0].Draft.Sources = []memory.SourceRef{{Memory: &source.Ref, Version: 1}}
	result, err = s.Commit(ctx, set)
	if err != nil {
		t.Fatal(err)
	}
	if err = result.ValidateFor(set); err != nil {
		t.Fatal(err)
	}
	if result.Outcomes[0].Memory.Version != 2 {
		t.Fatal("version did not advance")
	}
	result.Outcomes[0].Memory.Content = "mutated"
	current, _ = s.Get(ctx, first.Ref)
	if current.Content != "changed" {
		t.Fatal("receipt aliases store")
	}
	for _, kind := range []memory.ChangeKind{memory.ChangeSupersede, memory.ChangeForget} {
		set = changeSet(current, kind)
		result, err = s.Commit(ctx, set)
		if err != nil {
			t.Fatal(err)
		}
		if err = result.ValidateFor(set); err != nil {
			t.Fatal(err)
		}
		current = *result.Outcomes[0].Memory
	}
}

func TestCASCompetitionAcrossStores(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")
	a := openTest(t, path, testSpace())
	b := openTest(t, path, testSpace())
	original := record("target", testPartition("alice", "facts"))
	if _, err := a.Create(ctx, original); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, s := range []*Store{a, b} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			<-start
			_, err := s.Commit(ctx, changeSet(original, memory.ChangeReplace))
			results <- err
		}(s)
	}
	close(start)
	wg.Wait()
	close(results)
	successes, conflicts := 0, 0
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, store.ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("CAS winners=%d conflicts=%d", successes, conflicts)
	}
	current, err := b.Get(ctx, original.Ref)
	if err != nil || current.Version != 2 {
		t.Fatalf("final version: %+v %v", current, err)
	}
}

func TestInvalidBatchesAndSignedVersionRange(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(t.TempDir(), "memory.db"), testSpace())
	p := testPartition("alice", "facts")
	ref := memory.MemoryRef{Partition: p, ID: "first"}
	draft := memory.Draft{Kind: memory.KindFact, Content: "fact"}
	set := memory.ChangeSet{OperationID: "op", Partition: p, Changes: []memory.Change{{Ref: ref, Kind: memory.ChangeCreate, Draft: &draft}, {Ref: memory.MemoryRef{Partition: p, ID: "second"}, Kind: memory.ChangeReplace, ExpectedVersion: math.MaxInt64, Draft: &draft}}}
	if _, err := s.Commit(ctx, set); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("version overflow: %v", err)
	}
	if _, err := s.Get(ctx, ref); !errors.Is(err, memory.ErrNotFound) {
		t.Fatal("invalid tail caused first record mutation")
	}
	batch := indexBatch(ref, 1, store.IndexUpsert, []float32{1, 0})
	batch.Changes = append(batch.Changes, store.VectorChange{Snapshot: memory.VersionedRef{Ref: memory.MemoryRef{Partition: p, ID: "second"}, Version: 1}, Action: store.IndexUpsert, Vector: []float32{0}})
	if _, err := s.ApplyVectors(ctx, batch); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("invalid vector tail: %v", err)
	}
	got, err := s.SearchVector(ctx, store.VectorQuery{Partition: p, Space: testSpace(), Vector: []float32{1, 0}, Limit: 10})
	if err != nil || len(got.Hits) != 0 {
		t.Fatal("invalid vector tail caused first mutation")
	}
}

func TestIndexVersionConflictsAndPartialValidBatch(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(t.TempDir(), "memory.db"), testSpace())
	p := testPartition("alice", "facts")
	ref := memory.MemoryRef{Partition: p, ID: "first"}
	initial := indexBatch(ref, 2, store.IndexUpsert, []float32{1, 0})
	for i := 0; i < 2; i++ {
		result, err := s.ApplyVectors(ctx, initial)
		if err != nil || result.Outcomes[0].Status != store.IndexApplied {
			t.Fatalf("idempotency failed: %+v %v", result, err)
		}
	}
	conflict := indexBatch(ref, 2, store.IndexUpsert, []float32{0, 1})
	result, err := s.ApplyVectors(ctx, conflict)
	if !errors.Is(err, store.ErrIndexRejected) || result.Outcomes[0].Status != store.IndexRejected {
		t.Fatalf("same version conflict ignored: %+v %v", result, err)
	}
	mixed := indexBatch(ref, 1, store.IndexUpsert, []float32{0, 1})
	other := memory.MemoryRef{Partition: p, ID: "other"}
	mixed.Changes = append(mixed.Changes, store.VectorChange{Snapshot: memory.VersionedRef{Ref: other, Version: 1}, Action: store.IndexUpsert, Vector: []float32{1, 0}})
	result, err = s.ApplyVectors(ctx, mixed)
	if !errors.Is(err, store.ErrConflict) || result.Outcomes[0].Status != store.IndexStale || result.Outcomes[1].Status != store.IndexApplied {
		t.Fatalf("partial index outcomes incorrect: %+v %v", result, err)
	}
	if _, err = s.ApplyVectors(ctx, indexBatch(ref, 3, store.IndexRemove, nil)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ApplyVectors(ctx, indexBatch(ref, 2, store.IndexUpsert, []float32{1, 0})); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("delete watermark ignored: %v", err)
	}
}

func TestMetricsAndVectorValidation(t *testing.T) {
	for _, metric := range []embedding.Metric{embedding.MetricCosine, embedding.MetricDot, embedding.MetricEuclidean} {
		t.Run(string(metric), func(t *testing.T) {
			ctx := context.Background()
			space := testSpace()
			space.Metric = metric
			s := openTest(t, filepath.Join(t.TempDir(), "memory.db"), space)
			p := testPartition("alice", "facts")
			for _, entry := range []struct {
				id     string
				vector []float32
			}{{"aligned", []float32{1, 0}}, {"far", []float32{0, 2}}} {
				batch := indexBatch(memory.MemoryRef{Partition: p, ID: entry.id}, 1, store.IndexUpsert, entry.vector)
				batch.Space = space
				if _, err := s.ApplyVectors(ctx, batch); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.SearchVector(ctx, store.VectorQuery{Partition: p, Space: space, Vector: []float32{1, 0}, Limit: 1})
			if err != nil || len(got.Hits) != 1 || got.Hits[0].Snapshot.Ref.ID != "aligned" {
				t.Fatalf("metric order wrong: %+v %v", got, err)
			}
			for _, vector := range [][]float32{{1}, {float32(math.Inf(1)), 0}, {float32(math.NaN()), 0}} {
				if _, err := s.SearchVector(ctx, store.VectorQuery{Partition: p, Space: space, Vector: vector, Limit: 1}); !errors.Is(err, memory.ErrInvalid) {
					t.Fatalf("bad vector accepted %v: %v", vector, err)
				}
			}
			if metric == embedding.MetricCosine {
				if _, err := s.SearchVector(ctx, store.VectorQuery{Partition: p, Space: space, Vector: []float32{0, 0}, Limit: 1}); !errors.Is(err, memory.ErrInvalid) {
					t.Fatal("cosine zero accepted")
				}
			}
		})
	}
}

func TestCancellationAndUnsupportedMetadata(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")
	s := openTest(t, path, testSpace())
	r := record("record", testPartition("alice", "facts"))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Create(canceled, r); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.Commit(canceled, changeSet(r, memory.ChangeForget)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.ApplyVectors(canceled, indexBatch(r.Ref, 1, store.IndexUpsert, []float32{1, 0})); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := Open(canceled, Config{Path: filepath.Join(t.TempDir(), "unused.db"), Space: testSpace()}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	wrong := testSpace()
	wrong.Dimensions = 3
	reopened, err := Open(ctx, Config{Path: path, Space: wrong, AllowSpaceChanges: true})
	if err != nil {
		t.Fatalf("open database under a new embedding space: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version=9"); err != nil {
		t.Fatal(err)
	}
	if reopened, err := Open(ctx, Config{Path: path, Space: testSpace()}); !errors.Is(err, memory.ErrInvalid) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatalf("future schema accepted: %v", err)
	}
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 9 {
		t.Fatalf("future schema reset: %d %v", version, err)
	}
	dir := t.TempDir()
	if bad, err := Open(ctx, Config{Path: dir, Space: testSpace()}); err == nil {
		bad.Close()
		t.Fatal("directory accepted as file")
	}
	corrupt := filepath.Join(t.TempDir(), "invalid.db")
	if err := os.WriteFile(corrupt, []byte("not SQLite"), 0600); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(ctx, Config{Path: corrupt, Space: testSpace()}); err == nil {
		bad.Close()
		t.Fatal("corrupt file overwritten")
	}
	data, _ := os.ReadFile(corrupt)
	if string(data) != "not SQLite" {
		t.Fatal("invalid file was mutated")
	}
}
