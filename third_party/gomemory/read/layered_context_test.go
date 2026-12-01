package read_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/inmemory"
	"github.com/solosw/gomemory/pack"
	"github.com/solosw/gomemory/read"
	"github.com/solosw/gomemory/store"
)

type contextRecallFunc func(context.Context, memory.Query) (memory.RecallResult, error)

func (f contextRecallFunc) Recall(ctx context.Context, q memory.Query) (memory.RecallResult, error) {
	return f(ctx, q)
}

type contextGetFunc func(context.Context, memory.MemoryRef) (memory.Memory, error)

func (f contextGetFunc) Get(ctx context.Context, ref memory.MemoryRef) (memory.Memory, error) {
	return f(ctx, ref)
}
func contextScope() memory.Scope {
	return memory.Scope{Tenant: "test", Namespace: "context", OwnerType: "user", OwnerID: "alice"}
}
func contextRecord(layer, id, content string) memory.Memory {
	return memory.Memory{Ref: memory.MemoryRef{Partition: memory.Partition{Scope: contextScope(), Layer: layer}, ID: id}, Kind: memory.KindRaw, Content: content, Version: 1, Status: memory.StatusActive, RecordedAt: time.Date(2023, 5, 8, 0, 0, 0, 0, time.UTC)}
}
func contextRef(record memory.Memory) memory.VersionedRef {
	return memory.VersionedRef{Ref: record.Ref, Version: record.Version}
}
func contextMemorySource(record memory.Memory) memory.SourceRef {
	ref := record.Ref
	return memory.SourceRef{Memory: &ref, Version: record.Version}
}
func contextSource(records ...memory.Memory) read.RecallSource {
	return contextRecallFunc(func(context.Context, memory.Query) (memory.RecallResult, error) {
		var out memory.RecallResult
		for _, r := range records {
			out.Candidates = append(out.Candidates, memory.Candidate{Memory: r.Clone()})
		}
		return out, nil
	})
}

// Test-only units count serialized bytes. Production must inject its tokenizer.
func contextCounter() pack.TokenCounter {
	return pack.TokenCounterFunc(func(_ context.Context, s string) (int, error) { return len(s), nil })
}
func contextConfig(records ...memory.Memory) read.LayeredContextConfig {
	return read.LayeredContextConfig{Scope: contextScope(), Counter: contextCounter(), Inputs: []read.ContextInput{{Name: "semantic", Layer: "semantic", Source: contextSource(records...), RequireEvidence: true}}, EvidencePartitions: []memory.Partition{{Scope: contextScope(), Layer: "episodic"}}}
}
func contextReader(t *testing.T, c read.LayeredContextConfig) *read.LayeredContext {
	t.Helper()
	r, err := read.NewLayeredContext(c)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func contextRequest() read.ContextRequest {
	return read.ContextRequest{Query: memory.Query{Scope: contextScope(), Text: "Where did Alice move from?", Limit: 10}, MaxTokens: 100000}
}
func contextStore(t *testing.T, records ...memory.Memory) *inmemory.Repository {
	t.Helper()
	r := inmemory.New()
	for _, record := range records {
		if _, err := r.Create(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestLayeredContextBindsFactToBothOriginalsAndDeduplicates(t *testing.T) {
	a := contextRecord("episodic", "A", "I left my home country four years ago.")
	a.Sources = []memory.SourceRef{{ID: "turn-A", Role: "user"}}
	b := contextRecord("episodic", "B", "My home country is Sweden.")
	b.Sources = []memory.SourceRef{{ID: "turn-B", Role: "user"}}
	fact := contextRecord("semantic", "fact", "Alice left Sweden about four years before message A.")
	fact.Kind = memory.KindFact
	fact.Sources = []memory.SourceRef{contextMemorySource(a), contextMemorySource(b), contextMemorySource(a)}
	c := contextConfig(fact, fact)
	c.Reader = contextStore(t, a, b)
	c.Inputs = append(c.Inputs, read.ContextInput{Name: "episodic", Layer: "episodic", Source: contextSource(a, b)})
	r := contextReader(t, c)
	result, err := r.ReadContext(context.Background(), contextRequest())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Bundle.Items) != 3 || len(result.Ranked) != 1 {
		t.Fatalf("want one fact and two originals, got %+v", result)
	}
	byRef := map[memory.MemoryRef]pack.Item{}
	for _, item := range result.Bundle.Items {
		if _, ok := byRef[item.Snapshot.Ref]; ok {
			t.Fatal("duplicate record")
		}
		byRef[item.Snapshot.Ref] = item
	}
	if byRef[fact.Ref].Metadata.EvidenceStatus != "complete" || byRef[a.Ref].Metadata.Section != "evidence" || byRef[b.Ref].Content != b.Content {
		t.Fatalf("missing attribution: %+v", byRef)
	}
	keys := map[string]bool{}
	for _, source := range result.Bundle.Sources {
		v, _ := json.Marshal(source)
		if keys[string(v)] {
			t.Fatal("duplicate bundle source")
		}
		keys[string(v)] = true
	}
	if len(keys) != 4 {
		t.Fatalf("source union lost provenance: %+v", result.Bundle.Sources)
	}
	text, err := pack.RenderContext(result.Bundle)
	if err != nil || len(text) != result.Bundle.TokenCount {
		t.Fatalf("whole serialization not counted: %d/%d %v", len(text), result.Bundle.TokenCount, err)
	}
	result.Bundle.Items[1].Sources[0].ID = "changed"
	again, err := r.ReadContext(context.Background(), contextRequest())
	if err != nil || again.Bundle.Items[1].Sources[0].ID != "turn-A" {
		t.Fatal("caller mutation escaped", err)
	}
}

func TestLayeredContextRejectsUnavailableEvidenceAndKeepsOtherResults(t *testing.T) {
	good := contextRecord("episodic", "good", "An independent original remains available.")
	for _, tc := range []struct {
		name     string
		mutate   func(*memory.Memory, *memory.Memory)
		want     error
		wantGets int
	}{
		{"stale", func(f, e *memory.Memory) { e.Version = 2 }, store.ErrConflict, 1},
		{"expired", func(f, e *memory.Memory) { at := time.Now().Add(-time.Hour); e.ExpiresAt = &at }, store.ErrConflict, 1},
		{"deleted", func(f, e *memory.Memory) { e.Status = memory.StatusDeleted }, store.ErrConflict, 1},
		{"missing", func(f, e *memory.Memory) {}, memory.ErrNotFound, 1},
		{"foreign-scope", func(f, e *memory.Memory) { f.Sources[0].Memory.Partition.Scope.OwnerID = "bob" }, memory.ErrInvalid, 0},
		{"foreign-layer", func(f, e *memory.Memory) { f.Sources[0].Memory.Partition.Layer = "private" }, memory.ErrInvalid, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence := contextRecord("episodic", "source", "A source.")
			fact := contextRecord("semantic", "fact", "A derived claim.")
			fact.Sources = []memory.SourceRef{contextMemorySource(evidence)}
			tc.mutate(&fact, &evidence)
			gets := 0
			c := contextConfig(fact)
			c.Reader = contextGetFunc(func(_ context.Context, ref memory.MemoryRef) (memory.Memory, error) {
				gets++
				if tc.name == "missing" {
					return memory.Memory{}, memory.ErrNotFound
				}
				return evidence, nil
			})
			c.Inputs = append(c.Inputs, read.ContextInput{Name: "episodic", Layer: "episodic", Source: contextSource(good)})
			result, err := contextReader(t, c).ReadContext(context.Background(), contextRequest())
			if !errors.Is(err, tc.want) || gets != tc.wantGets {
				t.Fatalf("err=%v gets=%d", err, gets)
			}
			if len(result.Bundle.Items) != 1 || result.Bundle.Items[0].Snapshot.Ref != good.Ref || len(result.Ranked) != 1 {
				t.Fatalf("unsupported fact exposed or partial result lost: %+v", result)
			}
		})
	}
}

func TestLayeredContextChecksExternalIDAndRoleAfterResolution(t *testing.T) {
	for _, tc := range []struct {
		name, id, role string
		want           error
	}{
		{"exact", "turn-1", "user", nil}, {"different-id", "turn-2", "user", memory.ErrNotFound}, {"different-role", "turn-1", "assistant", memory.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence := contextRecord("episodic", "raw", "Original.")
			evidence.Sources = []memory.SourceRef{{ID: tc.id, Role: tc.role}}
			fact := contextRecord("semantic", "fact", "Claim.")
			fact.Sources = []memory.SourceRef{{ID: "turn-1", Role: "user"}}
			c := contextConfig(fact)
			c.Reader = contextStore(t, evidence)
			c.ResolveSources = func(_ context.Context, record memory.Memory) ([]memory.VersionedRef, error) {
				record.Sources[0].ID = "attempted mutation"
				return []memory.VersionedRef{contextRef(evidence)}, nil
			}
			result, err := contextReader(t, c).ReadContext(context.Background(), contextRequest())
			if tc.want != nil {
				if !errors.Is(err, tc.want) || len(result.Bundle.Items) != 0 {
					t.Fatalf("forged mapping accepted: %+v %v", result, err)
				}
			} else if err != nil || len(result.Bundle.Items) != 2 || result.Bundle.Items[0].Sources[0].ID != "turn-1" {
				t.Fatalf("exact mapping rejected: %+v %v", result, err)
			}
		})
	}
}

func TestLayeredContextBudgetKeepsWholeGroupsAndTriesShorterCandidates(t *testing.T) {
	shortRaw := contextRecord("episodic", "short-raw", "Short original.")
	short := contextRecord("semantic", "short", "Short fact.")
	short.Sources = []memory.SourceRef{contextMemorySource(shortRaw)}
	longRaw := contextRecord("episodic", "long-raw", strings.Repeat("long original ", 2000))
	long := contextRecord("semantic", "long", "A short-looking claim with huge required evidence.")
	long.Sources = []memory.SourceRef{contextMemorySource(longRaw)}
	c := contextConfig(short)
	c.Reader = contextStore(t, shortRaw, longRaw)
	baseline, err := contextReader(t, c).ReadContext(context.Background(), contextRequest())
	if err != nil {
		t.Fatal(err)
	}
	c.Inputs[0].Source = contextSource(long, short)
	req := contextRequest()
	req.MaxTokens = baseline.Bundle.TokenCount
	result, err := contextReader(t, c).ReadContext(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Bundle.Items) != 2 || result.Bundle.Items[0].Snapshot.Ref != short.Ref || result.Bundle.Items[1].Snapshot.Ref != shortRaw.Ref {
		t.Fatalf("isolated claim or shorter candidate lost: %+v", result.Bundle)
	}
	if result.Bundle.TokenCount != req.MaxTokens || len(result.Omissions) == 0 || result.Omissions[0].Reason != "token_budget" {
		t.Fatalf("budget decision not recorded: %+v", result)
	}
	// Less than a complete small group must never expose just its claim.
	req.MaxTokens = baseline.Bundle.TokenCount - 1
	c.Inputs[0].Source = contextSource(short)
	result, err = contextReader(t, c).ReadContext(context.Background(), req)
	if err != nil || len(result.Bundle.Items) != 0 {
		t.Fatalf("partial evidence group emitted: %+v %v", result, err)
	}
}

func TestLayeredContextRejectsForeignCallerBeforePlugins(t *testing.T) {
	calls := 0
	c := read.LayeredContextConfig{Scope: contextScope(), Inputs: []read.ContextInput{{Name: "raw", Layer: "episodic", Source: contextRecallFunc(func(context.Context, memory.Query) (memory.RecallResult, error) {
		calls++
		return memory.RecallResult{}, nil
	})}}, Counter: pack.TokenCounterFunc(func(context.Context, string) (int, error) { calls++; return 0, nil })}
	req := contextRequest()
	req.Query.Scope.OwnerID = "bob"
	_, err := contextReader(t, c).ReadContext(context.Background(), req)
	if !errors.Is(err, memory.ErrInvalid) || calls != 0 {
		t.Fatalf("scope checked after plugin access: %v calls=%d", err, calls)
	}
}

func TestLayeredContextPreservesPartialErrorsAndCancellation(t *testing.T) {
	cause := errors.New("backend unavailable")
	first := contextRecord("episodic", "first", "Already confirmed partial result.")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	after := false
	c := read.LayeredContextConfig{Scope: contextScope(), Counter: contextCounter(), Inputs: []read.ContextInput{
		{Name: "first", Layer: "episodic", Source: contextRecallFunc(func(context.Context, memory.Query) (memory.RecallResult, error) {
			return memory.RecallResult{Candidates: []memory.Candidate{{Memory: first}}}, cause
		})},
		{Name: "cancel", Layer: "episodic", Source: contextRecallFunc(func(context.Context, memory.Query) (memory.RecallResult, error) {
			cancel()
			return memory.RecallResult{}, context.Canceled
		})},
		{Name: "after", Layer: "episodic", Source: contextRecallFunc(func(context.Context, memory.Query) (memory.RecallResult, error) {
			after = true
			return memory.RecallResult{}, nil
		})},
	}}
	result, err := contextReader(t, c).ReadContext(ctx, contextRequest())
	if !errors.Is(err, cause) || !errors.Is(err, context.Canceled) || after || len(result.Bundle.Items) != 1 || result.Bundle.Items[0].Snapshot.Ref != first.Ref {
		t.Fatalf("partial result/error/cancellation lost: %+v err=%v after=%v", result, err, after)
	}
}

func TestLayeredContextRejectsNegativeCounterAndPreservesCounterCause(t *testing.T) {
	cause := errors.New("tokenizer failed")
	for _, tc := range []struct {
		name      string
		count     int
		err, want error
	}{{"negative", -1, nil, memory.ErrInvalid}, {"counter error", 0, cause, cause}} {
		t.Run(tc.name, func(t *testing.T) {
			c := read.LayeredContextConfig{Scope: contextScope(), Inputs: []read.ContextInput{{Name: "raw", Layer: "episodic", Source: contextSource(contextRecord("episodic", "raw", "Original."))}}, Counter: pack.TokenCounterFunc(func(context.Context, string) (int, error) { return tc.count, tc.err })}
			result, err := contextReader(t, c).ReadContext(context.Background(), contextRequest())
			if !errors.Is(err, tc.want) || len(result.Bundle.Items) != 0 {
				t.Fatalf("invalid count accepted: %+v %v", result, err)
			}
		})
	}
}

func TestLayeredContextExplicitScopeBindingAndRecentQuery(t *testing.T) {
	session := contextScope()
	session.OwnerType = "session"
	session.OwnerID = "alice-session"
	working := contextRecord("working", "recent", "Most recent message.")
	working.Ref.Partition.Scope = session
	var seen memory.Query
	c := read.LayeredContextConfig{Scope: contextScope(), Counter: contextCounter(), Inputs: []read.ContextInput{{Name: "working", Scope: session, Layer: "working", Recent: true, Limit: 3, Source: contextRecallFunc(func(_ context.Context, q memory.Query) (memory.RecallResult, error) {
		seen = q
		return memory.RecallResult{Candidates: []memory.Candidate{{Memory: working}}}, nil
	})}}}
	result, err := contextReader(t, c).ReadContext(context.Background(), contextRequest())
	if err != nil || seen.Scope != session || seen.Text != "" || seen.Limit != 3 || len(result.Bundle.Items) != 1 {
		t.Fatalf("scope binding changed: %+v %+v %v", seen, result, err)
	}
	if !reflect.DeepEqual(result.Bundle.Items[0].Snapshot, contextRef(working)) {
		t.Fatal("input scope rewritten to root scope")
	}
}

// A valid group may expire while a subsequent source is slow. The final
// output must drop the dependent fact as well as the expired original.
func TestLayeredContextRechecksEarlierEvidenceAfterSlowRecall(t *testing.T) {
	evidence := contextRecord("episodic", "expires", "A short-lived original.")
	fact := contextRecord("semantic", "derived", "A fact depending on that original.")
	fact.Sources = []memory.SourceRef{contextMemorySource(evidence)}
	good := contextRecord("episodic", "independent", "An independent valid original.")
	var expiry time.Time
	counted := 0
	c := contextConfig(fact)
	c.Counter = pack.TokenCounterFunc(func(_ context.Context, text string) (int, error) { counted++; return len(text), nil })
	c.Inputs[0].Source = contextRecallFunc(func(context.Context, memory.Query) (memory.RecallResult, error) {
		expiry = time.Now().Add(250 * time.Millisecond)
		return memory.RecallResult{Candidates: []memory.Candidate{{Memory: fact}}}, nil
	})
	c.Reader = contextGetFunc(func(context.Context, memory.MemoryRef) (memory.Memory, error) {
		copy := evidence.Clone()
		copy.ExpiresAt = &expiry
		return copy, nil
	})
	c.Inputs = append(c.Inputs, read.ContextInput{Name: "slow", Layer: "episodic", Source: contextRecallFunc(func(ctx context.Context, _ memory.Query) (memory.RecallResult, error) {
		if counted == 0 {
			t.Fatal("first group never reached budgeting")
		}
		timer := time.NewTimer(time.Until(expiry) + time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return memory.RecallResult{}, ctx.Err()
		case <-timer.C:
		}
		return memory.RecallResult{Candidates: []memory.Candidate{{Memory: good}}}, nil
	})})
	result, err := contextReader(t, c).ReadContext(context.Background(), contextRequest())
	if !errors.Is(err, store.ErrConflict) || len(result.Bundle.Items) != 1 || result.Bundle.Items[0].Snapshot.Ref != good.Ref {
		t.Fatalf("expired supporting evidence or its dependent fact survived final assembly: %+v err=%v", result.Bundle, err)
	}
	text, renderErr := pack.RenderContext(result.Bundle)
	if renderErr != nil || len(text) != result.Bundle.TokenCount {
		t.Fatalf("remaining output not recounted: %v", renderErr)
	}
}

func TestLayeredContextCancellationInsideCounterKeepsAcceptedPartial(t *testing.T) {
	first := contextRecord("episodic", "first", "First accepted original.")
	second := contextRecord("episodic", "second", "Do not expose this uncounted original.")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	c := read.LayeredContextConfig{Scope: contextScope(), Inputs: []read.ContextInput{{Name: "raw", Layer: "episodic", Source: contextSource(first, second)}}, Counter: pack.TokenCounterFunc(func(_ context.Context, text string) (int, error) {
		calls++
		if calls == 2 {
			cancel()
			return 0, context.Canceled
		}
		return len(text), nil
	})}
	result, err := contextReader(t, c).ReadContext(ctx, contextRequest())
	if !errors.Is(err, context.Canceled) || len(result.Bundle.Items) != 1 || result.Bundle.Items[0].Snapshot.Ref != first.Ref {
		t.Fatalf("tokenizer cancellation lost valid partial or exposed uncounted text: %+v err=%v", result.Bundle, err)
	}
	text, renderErr := pack.RenderContext(result.Bundle)
	if renderErr != nil || len(text) != result.Bundle.TokenCount {
		t.Fatalf("partial result count changed: %v", renderErr)
	}
}
