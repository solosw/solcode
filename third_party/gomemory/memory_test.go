package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/inmemory"
	"github.com/solosw/gomemory/read"
	"github.com/solosw/gomemory/retrieve"
	"github.com/solosw/gomemory/write"
)

func testScope() memory.Scope {
	return memory.Scope{Tenant: "tenant", Namespace: "assistant", OwnerType: "user", OwnerID: "alice"}
}

func testConfig(t *testing.T) memory.Config {
	t.Helper()
	repo := inmemory.New()
	writer, err := write.NewRaw(repo)
	if err != nil {
		t.Fatal(err)
	}
	retriever, err := retrieve.NewRepository(repo)
	if err != nil {
		t.Fatal(err)
	}
	return memory.Config{
		Layers: []memory.LayerSpec{
			{Name: "facts", Writer: writer, Retriever: retriever},
			{Name: "other", Writer: writer, Retriever: retriever},
		},
		WritePlan: write.To("facts"), ReadPlan: read.From("facts"),
	}
}

func newEngine(t *testing.T, config memory.Config) *memory.Engine {
	t.Helper()
	engine, err := memory.New(config)
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func TestRoundTripAndScopeIsolation(t *testing.T) {
	ctx := context.Background()
	config := testConfig(t)
	engine := newEngine(t, config)
	scope := testScope()
	result, err := engine.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "Go 记忆库"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Memories) != 1 || result.Memories[0].Kind != memory.KindRaw || result.Memories[0].Version != 1 {
		t.Fatalf("unexpected write result: %+v", result)
	}
	recalled, err := engine.Recall(ctx, memory.Query{Scope: scope, Text: "go"})
	if err != nil {
		t.Fatal(err)
	}
	if len(recalled.Candidates) != 1 || recalled.Candidates[0].Memory.Content != "Go 记忆库" {
		t.Fatalf("unexpected recall: %+v", recalled)
	}
	scopes := []memory.Scope{scope, scope, scope, scope}
	scopes[0].Tenant = "other"
	scopes[1].Namespace = "other"
	scopes[2].OwnerType = "project"
	scopes[3].OwnerID = "bob"
	for _, other := range scopes {
		got, err := engine.Recall(ctx, memory.Query{Scope: other})
		if err != nil || len(got.Candidates) != 0 {
			t.Fatalf("scope leakage for %+v: %+v, %v", other, got, err)
		}
	}
	config.ReadPlan = read.From("other")
	otherLayer := newEngine(t, config)
	got, err := otherLayer.Recall(ctx, memory.Query{Scope: scope})
	if err != nil || len(got.Candidates) != 0 {
		t.Fatalf("layer leakage: %+v, %v", got, err)
	}
}

func TestCustomRouting(t *testing.T) {
	config := testConfig(t)
	config.WritePlan = memory.WritePlanFunc(func(ctx context.Context, layers memory.Registry, req memory.RememberRequest) (memory.WriteResult, error) {
		layer := "facts"
		if req.Kind == memory.KindPreference {
			layer = "other"
		}
		return write.To(layer).ExecuteWrite(ctx, layers, req)
	})
	engine := newEngine(t, config)
	result, err := engine.Remember(context.Background(), memory.RememberRequest{
		Scope: testScope(), Kind: memory.KindPreference, Content: "偏好 Go",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Memories[0].Ref.Partition.Layer != "other" {
		t.Fatal("custom plan was not used")
	}
}

func TestVisibilityAndRawAppend(t *testing.T) {
	engine := newEngine(t, testConfig(t))
	ctx, scope := context.Background(), testScope()
	past := time.Now().Add(-time.Hour)
	for _, expiry := range []*time.Time{nil, nil, &past} {
		if _, err := engine.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "same", ExpiresAt: expiry}); err != nil {
			t.Fatal(err)
		}
	}
	result, err := engine.Recall(ctx, memory.Query{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != 2 {
		t.Fatalf("expected 2 live, non-deduplicated records: %+v", result)
	}
	if result.Candidates[0].Memory.Ref.ID == result.Candidates[1].Memory.Ref.ID {
		t.Fatal("IDs must differ")
	}
	if result.Candidates[0].Memory.RecordedAt.Before(result.Candidates[1].Memory.RecordedAt) {
		t.Fatal("records not ordered newest first")
	}
	result, err = engine.Recall(ctx, memory.Query{Scope: scope, Limit: 1})
	if err != nil || len(result.Candidates) != 1 {
		t.Fatalf("limit not honored: %+v, %v", result, err)
	}
	if (memory.Memory{Status: memory.StatusActive, ExpiresAt: &past}).VisibleAt(past) {
		t.Fatal("expiry boundary must be exclusive")
	}
}

func TestFinalRecallBoundaryAndDefaultLimit(t *testing.T) {
	config := testConfig(t)
	scope := testScope()
	good := memory.Memory{
		Ref:    memory.MemoryRef{Partition: memory.Partition{Scope: scope, Layer: "facts"}, ID: "good"},
		Status: memory.StatusActive, Content: "good",
	}
	foreign := good.Clone()
	foreign.Ref.Partition.Scope.OwnerID = "bob"
	deleted := good.Clone()
	deleted.Status = memory.StatusDeleted
	superseded := good.Clone()
	superseded.Status = memory.StatusSuperseded
	unknown := good.Clone()
	unknown.Ref.Partition.Layer = "missing"
	invalid := good.Clone()
	invalid.Ref.ID = ""
	past := time.Now().Add(-time.Hour)
	expired := good.Clone()
	expired.ExpiresAt = &past
	candidates := []memory.Candidate{}
	for _, record := range []memory.Memory{foreign, deleted, superseded, unknown, invalid, expired} {
		candidates = append(candidates, memory.Candidate{Memory: record})
	}
	for i := 0; i < 25; i++ {
		record := good.Clone()
		record.Ref.ID = fmt.Sprintf("good-%02d", i)
		candidates = append(candidates, memory.Candidate{Memory: record})
	}
	config.ReadPlan = memory.ReadPlanFunc(func(_ context.Context, _ memory.Registry, query memory.Query) (memory.RecallResult, error) {
		if query.Limit != memory.DefaultRecallLimit {
			t.Fatalf("unexpected default limit: %d", query.Limit)
		}
		return memory.RecallResult{Candidates: candidates}, nil
	})
	result, err := newEngine(t, config).Recall(context.Background(), memory.Query{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != memory.DefaultRecallLimit {
		t.Fatalf("unexpected candidates: %+v", result)
	}
	for _, c := range result.Candidates {
		if c.Memory.Content != "good" || c.Memory.Ref.Partition.Scope != scope ||
			c.Memory.Ref.Partition.Layer != "facts" || c.Memory.Ref.Validate() != nil || !c.Memory.VisibleAt(time.Now()) {
			t.Fatalf("invalid candidate passed engine boundary: %+v", c)
		}
	}
}

func TestPartialRecallResultStillFiltered(t *testing.T) {
	config := testConfig(t)
	failure := errors.New("retrieval interrupted")
	good := memory.Memory{
		Ref:     memory.MemoryRef{Partition: memory.Partition{Scope: testScope(), Layer: "facts"}, ID: "good"},
		Content: "visible", Status: memory.StatusActive,
	}
	foreign := good.Clone()
	foreign.Ref.Partition.Scope.OwnerID = "bob"
	config.ReadPlan = memory.ReadPlanFunc(func(context.Context, memory.Registry, memory.Query) (memory.RecallResult, error) {
		return memory.RecallResult{Candidates: []memory.Candidate{{Memory: foreign}, {Memory: good}}}, failure
	})
	result, err := newEngine(t, config).Recall(context.Background(), memory.Query{Scope: testScope()})
	if !errors.Is(err, failure) {
		t.Fatalf("lost original error: %v", err)
	}
	if len(result.Candidates) != 1 || result.Candidates[0].Memory.Ref != good.Ref {
		t.Fatalf("partial results bypassed filtering: %+v", result)
	}
}

func TestConfigAndRequestErrors(t *testing.T) {
	valid := testConfig(t)
	cases := []memory.Config{
		{},
		{Layers: valid.Layers},
		{Layers: []memory.LayerSpec{{Name: "empty"}}, ReadPlan: read.From("empty")},
		{Layers: append(append([]memory.LayerSpec{}, valid.Layers...), valid.Layers[0]), ReadPlan: valid.ReadPlan},
		{Layers: []memory.LayerSpec{{Name: " ", Writer: valid.Layers[0].Writer}}, WritePlan: valid.WritePlan},
	}
	for _, config := range cases {
		if _, err := memory.New(config); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("expected invalid config, got %v", err)
		}
	}
	engine := newEngine(t, valid)
	ctx := context.Background()
	for _, req := range []memory.RememberRequest{
		{Content: "missing scope"},
		{Scope: testScope(), Content: " "},
		{Scope: testScope(), Content: "x", Attributes: map[string]json.RawMessage{"bad": json.RawMessage("invalid")}},
	} {
		if _, err := engine.Remember(ctx, req); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("expected invalid request, got %v", err)
		}
	}
	if _, err := engine.Recall(ctx, memory.Query{Scope: testScope(), Limit: -1}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("expected invalid limit, got %v", err)
	}
	if _, err := write.NewRaw(nil); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("nil repository: %v", err)
	}
	if _, err := retrieve.NewRepository(nil); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("nil repository: %v", err)
	}
}

func TestCapabilitiesAndCancellation(t *testing.T) {
	ctx, scope := context.Background(), testScope()
	config := testConfig(t)
	config.WritePlan = write.To("missing")
	if _, err := newEngine(t, config).Remember(ctx, memory.RememberRequest{Scope: scope, Content: "x"}); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("expected missing layer, got %v", err)
	}
	config = testConfig(t)
	config.Layers[0].Writer = nil
	engine := newEngine(t, config)
	if _, err := engine.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "x"}); !errors.Is(err, memory.ErrCapability) {
		t.Fatalf("expected missing writer, got %v", err)
	}
	config = testConfig(t)
	config.Layers[0].Retriever = nil
	if _, err := newEngine(t, config).Recall(ctx, memory.Query{Scope: scope}); !errors.Is(err, memory.ErrCapability) {
		t.Fatalf("expected missing retriever, got %v", err)
	}
	config = testConfig(t)
	config.ReadPlan = read.From("missing")
	if _, err := newEngine(t, config).Recall(ctx, memory.Query{Scope: scope}); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("expected missing layer, got %v", err)
	}
	config = testConfig(t)
	config.WritePlan = nil
	if _, err := newEngine(t, config).Remember(ctx, memory.RememberRequest{Scope: scope, Content: "x"}); !errors.Is(err, memory.ErrCapability) {
		t.Fatalf("expected missing write plan, got %v", err)
	}
	config = testConfig(t)
	config.ReadPlan = nil
	if _, err := newEngine(t, config).Recall(ctx, memory.Query{Scope: scope}); !errors.Is(err, memory.ErrCapability) {
		t.Fatalf("expected missing read plan, got %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := engine.Remember(cancelled, memory.RememberRequest{Scope: scope, Content: "x"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if _, err := engine.Recall(cancelled, memory.Query{Scope: scope}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestConcurrentEngineCalls(t *testing.T) {
	config := testConfig(t)
	engine := newEngine(t, config)
	// Mutating the original registration slice must not change the engine.
	config.Layers[0].Name = "changed"
	const count = 32
	errs := make(chan error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := engine.Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "concurrent"})
			if err == nil {
				_, err = engine.Recall(context.Background(), memory.Query{Scope: testScope()})
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	result, err := engine.Recall(context.Background(), memory.Query{Scope: testScope(), Limit: count})
	if err != nil || len(result.Candidates) != count {
		t.Fatalf("lost records: %d, %v", len(result.Candidates), err)
	}
}
