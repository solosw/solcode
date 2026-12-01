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
	"github.com/solosw/gomemory/store"
)

func commitRef(id string) memory.MemoryRef {
	return memory.MemoryRef{Partition: record().Ref.Partition, ID: id}
}

func creation(id string) memory.Change {
	return memory.Change{Ref: commitRef(id), Kind: memory.ChangeCreate,
		Draft: &memory.Draft{Kind: memory.KindFact, Content: "original"}}
}

func changes(changes ...memory.Change) memory.ChangeSet {
	return memory.ChangeSet{OperationID: "op", Partition: commitRef("unused").Partition, Changes: changes}
}

func mustCommit(t *testing.T, repo *inmemory.Repository, set memory.ChangeSet) store.CommitResult {
	t.Helper()
	result, err := repo.Commit(context.Background(), set)
	if err != nil {
		t.Fatal(err)
	}
	if err := result.ValidateFor(set); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestCommitCASCompetition(t *testing.T) {
	repo := inmemory.New()
	mustCommit(t, repo, changes(creation("target")))
	const count = 24
	results := make(chan error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			change := creation("target")
			change.Kind, change.ExpectedVersion = memory.ChangeReplace, 1
			set := changes(change)
			result, err := repo.Commit(context.Background(), set)
			if validationErr := result.ValidateFor(set); validationErr != nil {
				results <- validationErr
				return
			}
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else if !errors.Is(err, store.ErrConflict) {
			t.Fatal(err)
		}
	}
	current, err := repo.Get(context.Background(), commitRef("target"))
	if err != nil || successes != 1 || current.Version != 2 {
		t.Fatalf("CAS winners=%d, record=%+v, error=%v", successes, current, err)
	}
}

func TestCommitPartialAndAtomic(t *testing.T) {
	for _, atomic := range []bool{false, true} {
		t.Run(map[bool]string{false: "partial", true: "atomic"}[atomic], func(t *testing.T) {
			repo := inmemory.New()
			mustCommit(t, repo, changes(creation("existing")))
			set := changes(creation("new"), creation("existing"))
			var result store.CommitResult
			var err error
			if atomic {
				result, err = repo.CommitAtomic(context.Background(), set)
			} else {
				result, err = repo.Commit(context.Background(), set)
			}
			if !errors.Is(err, store.ErrConflict) {
				t.Fatalf("expected conflict: %v", err)
			}
			if err := result.ValidateFor(set); err != nil {
				t.Fatal(err)
			}
			_, getErr := repo.Get(context.Background(), commitRef("new"))
			if atomic {
				if !errors.Is(getErr, memory.ErrNotFound) || result.Outcomes[0].Status != store.CommitRejected {
					t.Fatalf("atomic commit leaked a write: %+v, %v", result, getErr)
				}
			} else if getErr != nil || result.Outcomes[0].Status != store.CommitApplied {
				t.Fatalf("partial success was lost: %+v, %v", result, getErr)
			}
		})
	}
}

func TestCommitSourcePreconditions(t *testing.T) {
	repo, ctx := inmemory.New(), context.Background()
	source := creation("source")
	source.Ref.Partition.Layer = "raw"
	sourceSet := changes(source)
	sourceSet.Partition = source.Ref.Partition
	mustCommit(t, repo, sourceSet)
	derived := creation("summary")
	derived.Draft.Sources = []memory.SourceRef{{Memory: &source.Ref, Version: 1}}
	set := changes(derived)
	set.Preconditions = []memory.VersionedRef{{Ref: source.Ref, Version: 1}}
	mustCommit(t, repo, set)

	source.Kind, source.ExpectedVersion = memory.ChangeReplace, 1
	sourceSet.Changes = []memory.Change{source}
	mustCommit(t, repo, sourceSet)
	derived.Ref.ID = "stale-summary"
	set.Changes = []memory.Change{derived, creation("unrelated")}
	result, err := repo.Commit(ctx, set)
	if !errors.Is(err, store.ErrConflict) || result.ValidateFor(set) != nil {
		t.Fatalf("stale source result: %+v, %v", result, err)
	}
	for _, change := range set.Changes {
		if _, err := repo.Get(ctx, change.Ref); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("source conflict wrote %s: %v", change.Ref.ID, err)
		}
	}
	set.Preconditions[0].Version = 9
	set.Changes[0].Draft.Sources[0].Version = 9
	if _, err := repo.CommitAtomic(ctx, set); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("atomic source check: %v", err)
	}
}

func TestCommitCopiesAndStatusTransitions(t *testing.T) {
	repo, ctx := inmemory.New(), context.Background()
	start, end := time.Now().UTC(), time.Now().UTC().Add(time.Hour)
	change := creation("target")
	change.Draft.Attributes = map[string]json.RawMessage{"value": json.RawMessage(`"original"`)}
	change.Draft.ValidFrom, change.Draft.ValidUntil, change.Draft.ExpiresAt = &start, &end, &end
	change.Draft.Sources = []memory.SourceRef{{ID: "external", Role: "user"}}
	set := changes(change)
	result := mustCommit(t, repo, set)
	change.Draft.Attributes["value"][1] = 'X'
	change.Draft.Sources[0].ID = "bad"
	*change.Draft.ValidFrom = time.Time{}
	result.Outcomes[0].Memory.Content = "bad"
	result.Outcomes[0].Memory.Attributes["value"][1] = 'Y'
	result.Outcomes[0].Memory.Sources[0].ID = "bad"
	got, err := repo.Get(ctx, change.Ref)
	if err != nil || got.Content != "original" || string(got.Attributes["value"]) != `"original"` || got.Sources[0].ID != "external" || got.ValidFrom.IsZero() {
		t.Fatalf("commit aliases caller data: %+v, %v", got, err)
	}
	for i, kind := range []memory.ChangeKind{memory.ChangeSupersede, memory.ChangeForget} {
		statusChange := memory.Change{Ref: change.Ref, Kind: kind, ExpectedVersion: uint64(i + 1)}
		out := mustCommit(t, repo, changes(statusChange)).Outcomes[0].Memory
		wantStatus := memory.StatusSuperseded
		if kind == memory.ChangeForget {
			wantStatus = memory.StatusDeleted
		}
		if out.Version != uint64(i+2) || out.Status != wantStatus || out.Content != "original" {
			t.Fatalf("status transition: %+v", out)
		}
	}
}

func TestCommitValidatesWholeBatchAndCancellation(t *testing.T) {
	repo, ctx := inmemory.New(), context.Background()
	invalid := creation("bad")
	invalid.Draft.Content = ""
	set := changes(creation("good"), invalid)
	result, err := repo.Commit(ctx, set)
	if !errors.Is(err, memory.ErrInvalid) || len(result.Outcomes) != 2 {
		t.Fatalf("invalid batch: %+v, %v", result, err)
	}
	if _, err := repo.Get(ctx, commitRef("good")); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("invalid tail applied valid head: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	set = changes(creation("cancelled"))
	result, err = repo.Commit(cancelled, set)
	if !errors.Is(err, context.Canceled) || result.ValidateFor(set) != nil || result.Outcomes[0].Status != store.CommitRejected {
		t.Fatalf("cancelled result: %+v, %v", result, err)
	}
	if _, err := repo.Get(ctx, commitRef("cancelled")); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("cancelled batch wrote: %v", err)
	}
}

func TestCommitAtomicSuccessAndPrewriteSnapshot(t *testing.T) {
	repo := inmemory.New()
	mustCommit(t, repo, changes(creation("source")))
	update := creation("source")
	update.Kind, update.ExpectedVersion = memory.ChangeReplace, 1
	derived := creation("derived")
	derived.Draft.Sources = []memory.SourceRef{{Memory: &update.Ref, Version: 1}}
	set := changes(update, derived)
	set.Preconditions = []memory.VersionedRef{{Ref: update.Ref, Version: 1}}
	result, err := repo.CommitAtomic(context.Background(), set)
	if err != nil || result.ValidateFor(set) != nil || result.Outcomes[0].Status != store.CommitApplied || result.Outcomes[1].Status != store.CommitApplied {
		t.Fatalf("atomic source snapshot: %+v, %v", result, err)
	}
}
