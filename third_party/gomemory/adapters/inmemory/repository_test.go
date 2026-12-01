package inmemory_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/inmemory"
)

func record() memory.Memory {
	now := time.Now().UTC()
	ref := memory.MemoryRef{
		Partition: memory.Partition{
			Scope: memory.Scope{Tenant: "t", Namespace: "app", OwnerType: "user", OwnerID: "alice"},
			Layer: "facts",
		},
		ID: "same-id",
	}
	return memory.Memory{
		Ref: ref, Content: "original", Version: 1, Status: memory.StatusActive, RecordedAt: now,
		Attributes: map[string]json.RawMessage{"value": json.RawMessage(`"original"`)},
		ValidFrom:  &now, ValidUntil: &now, ExpiresAt: &now,
		Sources:    []memory.SourceRef{{ID: "source", Memory: &ref, Version: 1}},
		Supersedes: []memory.MemoryRef{ref},
	}
}

func mutate(m *memory.Memory) {
	m.Content = "changed"
	m.Attributes["value"][1] = 'X'
	*m.ValidFrom = time.Time{}
	*m.ValidUntil = time.Time{}
	*m.ExpiresAt = time.Time{}
	m.Sources[0].ID = "changed"
	m.Sources[0].Memory.ID = "changed"
	m.Supersedes[0].ID = "changed"
}

func assertOriginal(t *testing.T, m memory.Memory) {
	t.Helper()
	if m.Content != "original" || string(m.Attributes["value"]) != `"original"` ||
		m.ValidFrom.IsZero() || m.ValidUntil.IsZero() || m.ExpiresAt.IsZero() ||
		m.Sources[0].ID != "source" || m.Sources[0].Memory.ID != "same-id" || m.Supersedes[0].ID != "same-id" {
		t.Fatalf("mutable state leaked into repository: %+v", m)
	}
}

func TestDefensiveCopies(t *testing.T) {
	repo, ctx := inmemory.New(), context.Background()
	input := record()
	ref := input.Ref
	saved, err := repo.Create(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	mutate(&input)
	mutate(&saved)
	fetched, err := repo.Get(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	assertOriginal(t, fetched)
	mutate(&fetched)
	listed, err := repo.List(ctx, ref.Partition)
	if err != nil || len(listed) != 1 {
		t.Fatalf("list: %v, %v", listed, err)
	}
	assertOriginal(t, listed[0])
	mutate(&listed[0])
	again, err := repo.Get(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	assertOriginal(t, again)
}

func TestExactPartitionKeys(t *testing.T) {
	repo, ctx := inmemory.New(), context.Background()
	original := record()
	if _, err := repo.Create(ctx, original); err != nil {
		t.Fatal(err)
	}
	variants := make([]memory.Memory, 5)
	for i := range variants {
		variants[i] = original.Clone()
	}
	variants[0].Ref.Partition.Scope.Tenant = "other"
	variants[1].Ref.Partition.Scope.Namespace = "other"
	variants[2].Ref.Partition.Scope.OwnerType = "project"
	variants[3].Ref.Partition.Scope.OwnerID = "bob"
	variants[4].Ref.Partition.Layer = "other"
	for _, variant := range variants {
		if _, err := repo.Get(ctx, variant.Ref); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("cross-partition lookup: %v", err)
		}
		// An identical ID in a different partition is a distinct record.
		if _, err := repo.Create(ctx, variant); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range append(variants, original) {
		listed, err := repo.List(ctx, m.Ref.Partition)
		if err != nil || len(listed) != 1 || listed[0].Ref != m.Ref {
			t.Fatalf("partition leakage: %+v, %v", listed, err)
		}
	}
}

func TestConcurrentCreateIsAtomic(t *testing.T) {
	var repo inmemory.Repository
	const count = 24
	results := make(chan error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.Create(context.Background(), record())
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else if !errors.Is(err, memory.ErrAlreadyExists) {
			t.Fatal(err)
		}
	}
	if successes != 1 {
		t.Fatalf("expected one success, got %d", successes)
	}
}

func TestValidationAndCancellation(t *testing.T) {
	repo, ctx := inmemory.New(), context.Background()
	m := record()
	m.Version = 2
	if _, err := repo.Create(ctx, m); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("version validation: %v", err)
	}
	if _, err := repo.Get(ctx, memory.MemoryRef{}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("ref validation: %v", err)
	}
	if _, err := repo.List(ctx, memory.Partition{}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("scope validation: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := repo.Create(cancelled, record()); !errors.Is(err, context.Canceled) {
		t.Fatalf("create cancellation: %v", err)
	}
	if _, err := repo.Get(cancelled, record().Ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("get cancellation: %v", err)
	}
	if _, err := repo.List(cancelled, record().Ref.Partition); !errors.Is(err, context.Canceled) {
		t.Fatalf("list cancellation: %v", err)
	}
}
