package retrieve

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

type corpusFunc func(context.Context, memory.Partition) ([]memory.Memory, error)

func (f corpusFunc) Create(context.Context, memory.Memory) (memory.Memory, error) { panic("unused") }
func (f corpusFunc) Get(ctx context.Context, ref memory.MemoryRef) (memory.Memory, error) {
	rows, err := f(ctx, ref.Partition)
	if err != nil {
		return memory.Memory{}, err
	}
	for _, row := range rows {
		if row.Ref == ref {
			return row.Clone(), nil
		}
	}
	return memory.Memory{}, memory.ErrNotFound
}
func (f corpusFunc) List(ctx context.Context, p memory.Partition) ([]memory.Memory, error) {
	return f(ctx, p)
}

func partition() memory.Partition {
	return memory.Partition{Scope: memory.Scope{Tenant: "t", Namespace: "n", OwnerType: "conversation", OwnerID: "26"}, Layer: "locomo"}
}

func record(id, source, content string) memory.Memory {
	return memory.Memory{Ref: memory.MemoryRef{Partition: partition(), ID: id}, Version: 1, Status: memory.StatusActive,
		Kind: memory.KindRaw, Content: content, Sources: []memory.SourceRef{{ID: source}}}
}

func bm25(t *testing.T, f corpusFunc) *BM25 {
	t.Helper()
	b, err := NewBM25(BM25Config{Repository: f})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBM25BatchMatchesIndependentSearches(t *testing.T) {
	docs := []memory.Memory{record("a", "a", "amber moon telescope"), record("b", "b", "amber red planet"), record("c", "c", "violet moon"), record("d", "d", "amber moon amber")}
	b := bm25(t, func(context.Context, memory.Partition) ([]memory.Memory, error) { return docs, nil })
	queries := []memory.Memory{record("qa", "qa", "amber moon"), record("qb", "qb", "planet violet"), record("qc", "qc", "no matching term")}
	batch, err := b.RetrieveRelatedBatch(context.Background(), partition(), docs, queries, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != len(queries) {
		t.Fatal("query count mismatch")
	}
	for i, query := range queries {
		single, err := b.Retrieve(context.Background(), memory.RetrieveRequest{Query: memory.Query{Scope: partition().Scope, Text: query.Content, Limit: 4}, Layer: "locomo"})
		if err != nil {
			t.Fatal(err)
		}
		want := single[:min(3, len(single))]
		if len(batch[i]) != len(want) || (len(want) > 0 && !reflect.DeepEqual(batch[i], want)) {
			t.Fatalf("batch differs from independent BM25 for %q: got %+v want %+v", query.Content, batch[i], want)
		}
	}
}

func TestBM25FormulaFrequencyLengthAndUniqueQueryTerms(t *testing.T) {
	documents := []memory.Memory{
		record("short", "s1", "apple"), record("repeat", "s2", "apple apple"),
		record("long", "s3", "apple pear pear pear pear"), record("other", "s4", "pear"),
	}
	b := bm25(t, func(_ context.Context, p memory.Partition) ([]memory.Memory, error) {
		if p != partition() {
			t.Fatalf("wrong partition: %+v", p)
		}
		return documents, nil
	})
	query := store.TextQuery{Partition: partition(), Text: "APPLE apple", Limit: 10}
	hits, err := b.SearchText(context.Background(), query)
	if err != nil || len(hits) != 3 {
		t.Fatalf("search failed: %+v %v", hits, err)
	}
	expectedIDs := []string{"repeat", "short", "long"}
	frequency := []float64{2, 1, 1}
	length := []float64{2, 1, 5}
	for i, hit := range hits {
		idf := math.Log(1 + (4.0-3+0.5)/(3+0.5))
		expected := idf * frequency[i] * 2.2 / (frequency[i] + 1.2*(0.25+0.75*length[i]/2.25))
		if hit.Snapshot.Ref.ID != expectedIDs[i] || hit.Snapshot.Version != 1 || math.Abs(hit.Score-expected) > 1e-12 {
			t.Fatalf("unexpected BM25 formula/rank at %d: %+v want score %.15f", i, hit, expected)
		}
	}
	query.Text, query.Limit = "apple", 2
	limited, err := b.SearchText(context.Background(), query)
	if err != nil || !reflect.DeepEqual(limited, hits[:2]) {
		t.Fatalf("query term duplication or limit changed ranking: %+v %v", limited, err)
	}
}

func TestBM25IsolationVisibilityAndMetadataDoNotAffectStatistics(t *testing.T) {
	base := []memory.Memory{record("a", "a", "apple"), record("b", "b", "pear pear")}
	documents := append([]memory.Memory{}, base...)
	b := bm25(t, func(context.Context, memory.Partition) ([]memory.Memory, error) { return documents, nil })
	query := store.TextQuery{Partition: partition(), Text: "apple", Limit: 10}
	expected, err := b.SearchText(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	expired := record("expired", "x", "apple apple apple")
	past := time.Now().Add(-time.Hour)
	expired.ExpiresAt = &past
	deleted := record("deleted", "x", "apple apple apple")
	deleted.Status = memory.StatusDeleted
	superseded := record("superseded", "x", "apple apple apple")
	superseded.Status = memory.StatusSuperseded
	empty := record("empty", "x", "!!!")
	documents = append(documents, expired, deleted, superseded, empty)
	actual, err := b.SearchText(context.Background(), query)
	if err != nil || !reflect.DeepEqual(expected, actual) {
		t.Fatalf("invisible documents polluted statistics: %+v %v", actual, err)
	}
	foreignOwner := record("foreign", "x", "apple apple apple")
	foreignOwner.Ref.Partition.Scope.OwnerID = "other"
	foreignLayer := foreignOwner.Clone()
	foreignLayer.Ref.Partition = partition()
	foreignLayer.Ref.Partition.Layer = "other"
	invalid := record("invalid", "x", "apple apple apple")
	invalid.Version = 0
	documents = append(documents, foreignOwner, foreignLayer, invalid)
	actual, err = b.SearchText(context.Background(), query)
	if !errors.Is(err, memory.ErrInvalid) || !reflect.DeepEqual(expected, actual) {
		t.Fatalf("foreign/invalid records affected statistics: %+v %v", actual, err)
	}
}

func TestBM25StableSourceTiesUnicodeAndContentOnly(t *testing.T) {
	a := record("random-z", "A", "Café 2023 hiking")
	b := record("random-a", "B", "Café 2023 hiking")
	metadata := record("labels", "C", "pear")
	label, err := json.Marshal("secretlabel")
	if err != nil {
		t.Fatal(err)
	}
	metadata.Attributes = map[string]json.RawMessage{"answer": label}
	documents := []memory.Memory{b, metadata, a}
	index := bm25(t, func(context.Context, memory.Partition) ([]memory.Memory, error) { return documents, nil })
	hits, err := index.SearchText(context.Background(), store.TextQuery{Partition: partition(), Text: "CAFÉ,2023", Limit: 10})
	if err != nil || len(hits) != 2 || hits[0].Snapshot.Ref.ID != a.Ref.ID || hits[1].Snapshot.Ref.ID != b.Ref.ID {
		t.Fatalf("unicode/tie ordering: %+v %v", hits, err)
	}
	for _, text := range []string{"secretlabel"} {
		hits, err := index.SearchText(context.Background(), store.TextQuery{Partition: partition(), Text: text, Limit: 10})
		if err != nil || len(hits) != 0 {
			t.Fatalf("stemming/metadata unexpectedly indexed for %q: %+v %v", text, hits, err)
		}
	}
}

func TestBM25ErrorsValidationAndCancellation(t *testing.T) {
	if _, err := NewBM25(BM25Config{}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("missing corpus accepted: %v", err)
	}
	calls := 0
	cause := errors.New("partial list")
	b := bm25(t, func(context.Context, memory.Partition) ([]memory.Memory, error) {
		calls++
		return []memory.Memory{record("a", "a", "apple")}, cause
	})
	valid := store.TextQuery{Partition: partition(), Text: "apple", Limit: 1}
	hits, err := b.SearchText(context.Background(), valid)
	if len(hits) != 1 || !errors.Is(err, cause) {
		t.Fatalf("partial List error lost: %+v %v", hits, err)
	}
	for _, mutate := range []func(*store.TextQuery){
		func(q *store.TextQuery) { q.Limit = 0 }, func(q *store.TextQuery) { q.Limit = -1 },
		func(q *store.TextQuery) { q.Text = " " },
		func(q *store.TextQuery) { q.Partition.Scope.Tenant = "" },
	} {
		q := valid
		mutate(&q)
		if _, err := b.SearchText(context.Background(), q); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid query accepted: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.SearchText(ctx, valid); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("invalid/pre-cancelled query reached corpus: %v calls %d", err, calls)
	}
	ctx, cancel = context.WithCancel(context.Background())
	b = bm25(t, func(context.Context, memory.Partition) ([]memory.Memory, error) {
		cancel()
		return []memory.Memory{record("a", "a", "apple")}, cause
	})
	if _, err := b.SearchText(ctx, valid); !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
		t.Fatalf("in-flight cancellation/list error lost: %v", err)
	}
}
