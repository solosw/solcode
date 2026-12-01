package retrieve_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/store"
)

type textSearcherFunc func(context.Context, store.TextQuery) ([]store.Hit, error)

func (f textSearcherFunc) SearchText(ctx context.Context, req store.TextQuery) ([]store.Hit, error) {
	return f(ctx, req)
}

type textReaderFunc func(context.Context, memory.MemoryRef) (memory.Memory, error)

func (f textReaderFunc) Get(ctx context.Context, ref memory.MemoryRef) (memory.Memory, error) {
	return f(ctx, ref)
}

func textPartition() memory.Partition {
	return memory.Partition{Scope: memory.Scope{Tenant: "tenant", Namespace: "app", OwnerType: "user", OwnerID: "alice"}, Layer: "facts"}
}

func textRecord(id string, version uint64) memory.Memory {
	return memory.Memory{Ref: memory.MemoryRef{Partition: textPartition(), ID: id}, Content: id,
		Version: version, Status: memory.StatusActive}
}

func textHit(record memory.Memory, score float64) store.Hit {
	return store.Hit{Snapshot: memory.VersionedRef{Ref: record.Ref, Version: record.Version}, Score: score}
}

func textRequest() memory.RetrieveRequest {
	return memory.RetrieveRequest{Query: memory.Query{Scope: textPartition().Scope, Text: " query terms ", Limit: 5}, Layer: textPartition().Layer}
}

func textNew(t *testing.T, search store.TextSearcher, reader store.Reader, searchLimit int) *retrieve.Text {
	t.Helper()
	r, err := retrieve.NewText(retrieve.TextConfig{Index: search, Reader: reader, SearchLimit: searchLimit})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestTextPreservesSearchBoundaryOrderAndScores(t *testing.T) {
	first, second := textRecord("first", 3), textRecord("second", 1)
	var queries []store.TextQuery
	search := textSearcherFunc(func(_ context.Context, req store.TextQuery) ([]store.Hit, error) {
		queries = append(queries, req)
		return []store.Hit{textHit(first, -2), textHit(first, 99), textHit(second, 4)}, nil
	})
	var refs []memory.MemoryRef
	reader := textReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		refs = append(refs, ref)
		if ref == first.Ref {
			return first, nil
		}
		return second, nil
	})
	result, err := textNew(t, search, reader, 12).Retrieve(context.Background(), textRequest())
	if err != nil || len(result) != 2 || len(queries) != 1 {
		t.Fatalf("recall: %+v, %v, queries=%+v", result, err, queries)
	}
	wantQuery := store.TextQuery{Partition: textPartition(), Text: textRequest().Text, Limit: 12}
	if queries[0] != wantQuery || !reflect.DeepEqual(refs, []memory.MemoryRef{first.Ref, second.Ref}) {
		t.Fatalf("search boundary or successful deduplication lost: queries=%+v reads=%+v", queries, refs)
	}
	if result[0].Memory.Ref != first.Ref || result[0].RawScore != -2 || result[1].Memory.Ref != second.Ref || result[1].RawScore != 4 {
		t.Fatalf("backend order or native scores changed: %+v", result)
	}
	for _, candidate := range result {
		if candidate.Channel != "text" || candidate.Explanation != "raw lexical score; authoritative version verified" {
			t.Fatalf("unexpected channel or explanation: %+v", candidate)
		}
	}
}

func TestTextInvalidHitsNeverReachReader(t *testing.T) {
	valid := textRecord("valid", 1)
	var hits []store.Hit
	for i := 0; i < 5; i++ {
		foreign := valid
		switch i {
		case 0:
			foreign.Ref.Partition.Scope.Tenant = "other"
		case 1:
			foreign.Ref.Partition.Scope.Namespace = "other"
		case 2:
			foreign.Ref.Partition.Scope.OwnerType = "project"
		case 3:
			foreign.Ref.Partition.Scope.OwnerID = "bob"
		case 4:
			foreign.Ref.Partition.Layer = "other"
		}
		hits = append(hits, textHit(foreign, 1))
	}
	zeroVersion, emptyID := valid, valid
	zeroVersion.Version = 0
	emptyID.Ref.ID = " "
	hits = append(hits, textHit(zeroVersion, 1), textHit(emptyID, 1), textHit(valid, math.NaN()), textHit(valid, math.Inf(1)), textHit(valid, math.Inf(-1)), textHit(valid, 2))
	search := textSearcherFunc(func(context.Context, store.TextQuery) ([]store.Hit, error) { return hits, nil })
	calls := 0
	reader := textReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		calls++
		if ref != valid.Ref {
			t.Fatalf("invalid/foreign hit reached authoritative reader: %+v", ref)
		}
		return valid, nil
	})
	result, err := textNew(t, search, reader, 0).Retrieve(context.Background(), textRequest())
	if !errors.Is(err, memory.ErrInvalid) || calls != 1 || len(result) != 1 || result[0].Memory.Ref != valid.Ref {
		t.Fatalf("invalid hit handling: %+v, %v, calls=%d", result, err, calls)
	}
}

func TestTextFiltersMissingStaleInactiveExpiredAndWrongSnapshots(t *testing.T) {
	missing, stale, deleted := textRecord("missing", 1), textRecord("stale", 1), textRecord("deleted", 2)
	superseded, expired, wrong, valid := textRecord("superseded", 1), textRecord("expired", 1), textRecord("wrong", 1), textRecord("valid", 4)
	var hits []store.Hit
	for _, record := range []memory.Memory{missing, stale, deleted, superseded, expired, wrong, valid} {
		hits = append(hits, textHit(record, 1))
	}
	stale.Version++
	deleted.Status = memory.StatusDeleted
	superseded.Status = memory.StatusSuperseded
	past := time.Now().Add(-time.Hour)
	expired.ExpiresAt = &past
	wrongRef := wrong.Ref
	wrong.Ref.ID = "not-the-requested-id"
	records := map[memory.MemoryRef]memory.Memory{stale.Ref: stale, deleted.Ref: deleted, superseded.Ref: superseded, expired.Ref: expired, wrongRef: wrong, valid.Ref: valid}
	search := textSearcherFunc(func(context.Context, store.TextQuery) ([]store.Hit, error) { return hits, nil })
	reader := textReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		record, ok := records[ref]
		if !ok {
			return memory.Memory{}, memory.ErrNotFound
		}
		return record, nil
	})
	result, err := textNew(t, search, reader, 0).Retrieve(context.Background(), textRequest())
	if err != nil || len(result) != 1 || result[0].Memory.Ref != valid.Ref || result[0].Memory.Version != valid.Version {
		t.Fatalf("invalid snapshot escaped rehydration: %+v, %v", result, err)
	}
}

func TestTextOnlySuccessfulSnapshotsAreDeduplicated(t *testing.T) {
	stale, current := textRecord("updated", 1), textRecord("updated", 2)
	search := textSearcherFunc(func(context.Context, store.TextQuery) ([]store.Hit, error) {
		return []store.Hit{textHit(stale, 5), textHit(current, 3), textHit(current, 2)}, nil
	})
	calls := 0
	reader := textReaderFunc(func(context.Context, memory.MemoryRef) (memory.Memory, error) { calls++; return current, nil })
	result, err := textNew(t, search, reader, 0).Retrieve(context.Background(), textRequest())
	if err != nil || calls != 2 || len(result) != 1 || result[0].Memory.Version != 2 || result[0].RawScore != 3 {
		t.Fatalf("stale hit suppressed current snapshot: %+v, %v, calls=%d", result, err, calls)
	}
}

func TestTextReturnsIndependentAuthoritativeSnapshot(t *testing.T) {
	record := textRecord("copy", 2)
	expires := time.Now().Add(time.Hour)
	source := record.Ref
	record.ExpiresAt = &expires
	record.Attributes = map[string]json.RawMessage{"label": json.RawMessage("1")}
	record.Sources = []memory.SourceRef{{ID: "source", Memory: &source, Version: 1}}
	record.Supersedes = []memory.MemoryRef{source}
	before := record.Clone()
	search := textSearcherFunc(func(context.Context, store.TextQuery) ([]store.Hit, error) {
		return []store.Hit{textHit(record, 1)}, nil
	})
	reader := textReaderFunc(func(context.Context, memory.MemoryRef) (memory.Memory, error) { return record, nil })
	result, err := textNew(t, search, reader, 0).Retrieve(context.Background(), textRequest())
	if err != nil || len(result) != 1 {
		t.Fatalf("recall: %+v, %v", result, err)
	}
	result[0].Memory.Attributes["label"][0] = '2'
	*result[0].Memory.ExpiresAt = expires.Add(time.Hour)
	result[0].Memory.Sources[0].Memory.ID = "changed"
	result[0].Memory.Sources[0].ID = "changed"
	result[0].Memory.Supersedes[0].ID = "changed"
	if !reflect.DeepEqual(record, before) {
		t.Fatalf("returned snapshot shares authoritative mutable data: got=%+v want=%+v", record, before)
	}
}

func TestTextOverfetchAndOutputLimits(t *testing.T) {
	for _, tc := range []struct {
		name                                       string
		limit, searchLimit, wantSearch, wantOutput int
	}{
		{"overfetch", 1, 10, 10, 1},
		{"request-larger", 3, 1, 3, 3},
		{"default", 0, 0, memory.DefaultRecallLimit, memory.DefaultRecallLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := make(map[memory.MemoryRef]memory.Memory)
			var hits []store.Hit
			for i := 0; i < memory.DefaultRecallLimit+2; i++ {
				record := textRecord(string(rune('a'+i)), 1)
				records[record.Ref] = record
				hits = append(hits, textHit(record, float64(100-i)))
			}
			search := textSearcherFunc(func(_ context.Context, query store.TextQuery) ([]store.Hit, error) {
				if query.Limit != tc.wantSearch {
					t.Fatalf("search limit=%d want=%d", query.Limit, tc.wantSearch)
				}
				return hits, nil
			})
			calls := 0
			reader := textReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
				calls++
				return records[ref], nil
			})
			req := textRequest()
			req.Limit = tc.limit
			result, err := textNew(t, search, reader, tc.searchLimit).Retrieve(context.Background(), req)
			if err != nil || len(result) != tc.wantOutput || calls != tc.wantOutput {
				t.Fatalf("output limit: got=%d reads=%d want=%d err=%v", len(result), calls, tc.wantOutput, err)
			}
		})
	}
}

func TestTextPartialErrorsPreserveValidCandidatesAndCauses(t *testing.T) {
	searchFailure, readFailure := errors.New("one text shard failed"), errors.New("authoritative read failed")
	broken, valid := textRecord("broken", 1), textRecord("valid", 2)
	search := textSearcherFunc(func(context.Context, store.TextQuery) ([]store.Hit, error) {
		return []store.Hit{textHit(broken, 7), textHit(valid, 4)}, searchFailure
	})
	reader := textReaderFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
		if ref == broken.Ref {
			return memory.Memory{}, readFailure
		}
		return valid, nil
	})
	result, err := textNew(t, search, reader, 0).Retrieve(context.Background(), textRequest())
	if !errors.Is(err, searchFailure) || !errors.Is(err, readFailure) || len(result) != 1 || result[0].Memory.Ref != valid.Ref {
		t.Fatalf("partial candidates or original causes lost: %+v, %v", result, err)
	}
}

func TestTextRejectsInvalidConfigAndRequestsBeforeIO(t *testing.T) {
	search := textSearcherFunc(func(context.Context, store.TextQuery) ([]store.Hit, error) {
		t.Fatal("invalid input reached index")
		return nil, nil
	})
	reader := textReaderFunc(func(context.Context, memory.MemoryRef) (memory.Memory, error) {
		t.Fatal("invalid input reached reader")
		return memory.Memory{}, nil
	})
	for _, config := range []retrieve.TextConfig{{Reader: reader}, {Index: search}, {Index: search, Reader: reader, SearchLimit: -1}} {
		if r, err := retrieve.NewText(config); r != nil || !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid configuration accepted: %+v, %v", r, err)
		}
	}
	r := textNew(t, search, reader, 0)
	for _, mutate := range []func(*memory.RetrieveRequest){
		func(req *memory.RetrieveRequest) { req.Text = "   " },
		func(req *memory.RetrieveRequest) { req.Scope.OwnerID = "" },
		func(req *memory.RetrieveRequest) { req.Layer = "" },
		func(req *memory.RetrieveRequest) { req.Limit = -1 },
	} {
		req := textRequest()
		mutate(&req)
		if result, err := r.Retrieve(context.Background(), req); len(result) != 0 || !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid query accepted: %+v, %v", result, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if result, err := r.Retrieve(ctx, textRequest()); len(result) != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancellation lost: %+v, %v", result, err)
	}
}

func TestTextCancellationDuringSearchAndLastRead(t *testing.T) {
	t.Run("empty-search", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		failure := errors.New("partial search failure")
		search := textSearcherFunc(func(context.Context, store.TextQuery) ([]store.Hit, error) { cancel(); return nil, failure })
		reader := textReaderFunc(func(context.Context, memory.MemoryRef) (memory.Memory, error) {
			t.Fatal("canceled search reached reader")
			return memory.Memory{}, nil
		})
		result, err := textNew(t, search, reader, 0).Retrieve(ctx, textRequest())
		if len(result) != 0 || !errors.Is(err, context.Canceled) || !errors.Is(err, failure) {
			t.Fatalf("search cancellation or original cause lost: %+v, %v", result, err)
		}
	})
	t.Run("last-read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		record := textRecord("valid", 1)
		search := textSearcherFunc(func(context.Context, store.TextQuery) ([]store.Hit, error) {
			return []store.Hit{textHit(record, 1)}, nil
		})
		reader := textReaderFunc(func(context.Context, memory.MemoryRef) (memory.Memory, error) { cancel(); return record, nil })
		req := textRequest()
		req.Limit = 1
		result, err := textNew(t, search, reader, 0).Retrieve(ctx, req)
		if len(result) != 1 || result[0].Memory.Ref != record.Ref || !errors.Is(err, context.Canceled) {
			t.Fatalf("last-read partial result or cancellation lost: %+v, %v", result, err)
		}
	})
}
