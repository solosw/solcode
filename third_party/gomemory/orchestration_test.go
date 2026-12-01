package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/read"
	"github.com/solosw/gomemory/write"
)

func TestSequentialWritesPreserveCommitsOnRequiredFailure(t *testing.T) {
	config := testConfig(t)
	config.WritePlan = write.Sequence(
		write.Required("save", write.To("facts")),
		write.Optional("audit", write.To("missing-optional")),
		write.Required("required-failure", write.To("missing-required")),
		write.Required("never", write.To("other")),
	)
	engine := newEngine(t, config)
	result, err := engine.Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "keep committed"})
	if !errors.Is(err, memory.ErrNotFound) || len(result.Memories) != 1 {
		t.Fatalf("lost partial success: %+v, %v", result, err)
	}
	want := []memory.BranchStatus{memory.BranchSucceeded, memory.BranchFailed, memory.BranchFailed, memory.BranchSkipped}
	for i, status := range want {
		if result.Branches[i].Status != status {
			t.Fatalf("branch %d: %+v", i, result.Branches[i])
		}
	}
	got, err := engine.Recall(context.Background(), memory.Query{Scope: testScope()})
	if err != nil || len(got.Candidates) != 1 {
		t.Fatalf("prior commit was not retained: %+v, %v", got, err)
	}
	config.ReadPlan = read.From("other")
	got, err = newEngine(t, config).Recall(context.Background(), memory.Query{Scope: testScope()})
	if err != nil || len(got.Candidates) != 0 {
		t.Fatalf("skipped writer was executed: %+v, %v", got, err)
	}
}

func TestParallelWritesAndRequestIsolation(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		config := testConfig(t)
		mutate := memory.WritePlanFunc(func(ctx context.Context, registry memory.Registry, req memory.RememberRequest) (memory.WriteResult, error) {
			req.Attributes["value"][1] = 'X'
			req.Sources[0].ID = "changed"
			return write.To("facts").ExecuteWrite(ctx, registry, req)
		})
		check := memory.WritePlanFunc(func(ctx context.Context, registry memory.Registry, req memory.RememberRequest) (memory.WriteResult, error) {
			if string(req.Attributes["value"]) != `"original"` || req.Sources[0].ID != "source" {
				return memory.WriteResult{}, errors.New("request was shared between branches")
			}
			return write.To("other").ExecuteWrite(ctx, registry, req)
		})
		branches := []write.Branch{write.Required("mutate", mutate), write.Optional("missing", write.To("missing")), write.Required("check", check)}
		config.WritePlan = write.Sequence(branches...)
		if parallel {
			config.WritePlan = write.Parallel(2, branches...)
		}
		input := memory.RememberRequest{Scope: testScope(), Content: "data", Attributes: map[string]json.RawMessage{"value": json.RawMessage(`"original"`)}, Sources: []memory.SourceRef{{ID: "source"}}}
		result, err := newEngine(t, config).Remember(context.Background(), input)
		if err != nil || len(result.Memories) != 2 {
			t.Fatalf("fan-out failed: %+v, %v", result, err)
		}
		if result.Memories[0].Ref.Partition.Layer != "facts" || result.Memories[1].Ref.Partition.Layer != "other" {
			t.Fatal("non-deterministic result order")
		}
		if result.Branches[1].Required || result.Branches[1].Err == nil {
			t.Fatal("optional failure disappeared")
		}
		if string(input.Attributes["value"]) != `"original"` || input.Sources[0].ID != "source" {
			t.Fatal("caller input mutated")
		}
	}
}

func TestParallelRecallUnionAndOptionalFailure(t *testing.T) {
	config := testConfig(t)
	config.WritePlan = write.Parallel(2, write.Required("facts", write.To("facts")), write.Required("other", write.To("other")))
	config.ReadPlan = read.Parallel(2,
		read.Required("first", read.From("facts")),
		read.Optional("offline", read.From("missing")),
		read.Required("duplicate", read.From("facts")),
		read.Required("last", read.From("other")),
	)
	engine := newEngine(t, config)
	if _, err := engine.Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "match"}); err != nil {
		t.Fatal(err)
	}
	result, err := engine.Recall(context.Background(), memory.Query{Scope: testScope()})
	if err != nil || len(result.Candidates) != 2 {
		t.Fatalf("unexpected union: %+v, %v", result, err)
	}
	if result.Candidates[0].Memory.Ref.Partition.Layer != "facts" || result.Candidates[1].Memory.Ref.Partition.Layer != "other" {
		t.Fatal("unstable branch priority")
	}
	if !errors.Is(result.Branches[1].Err, memory.ErrNotFound) || result.Branches[1].Status != memory.BranchFailed {
		t.Fatal("optional error lost")
	}
	if result.Branches[2].Count != 1 {
		t.Fatal("branch count must be measured before deduplication")
	}
}

func TestSequentialRecallRetainsPartialResult(t *testing.T) {
	config := testConfig(t)
	config.ReadPlan = read.Sequence(read.Required("first", read.From("facts")), read.Required("failure", read.From("missing")), read.Required("never", read.From("other")))
	engine := newEngine(t, config)
	if _, err := engine.Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "match"}); err != nil {
		t.Fatal(err)
	}
	result, err := engine.Recall(context.Background(), memory.Query{Scope: testScope()})
	if !errors.Is(err, memory.ErrNotFound) || len(result.Candidates) != 1 || result.Branches[2].Status != memory.BranchSkipped {
		t.Fatalf("partial recall: %+v, %v", result, err)
	}
}

func TestRoutesSnapshotAndSkipUnselectedPlans(t *testing.T) {
	config := testConfig(t)
	routes := map[string]memory.WritePlan{"preference": write.To("other"), "default": write.To("facts")}
	config.WritePlan = write.Route(func(_ context.Context, req memory.RememberRequest) (string, error) {
		req.Attributes["value"][1] = 'X'
		return "preference", nil
	}, routes)
	routes["preference"] = write.To("missing")
	readRoutes := map[string]memory.ReadPlan{"selected": read.From("other"), "unselected": read.From("missing")}
	config.ReadPlan = read.Route(func(context.Context, memory.Query) (string, error) { return "selected", nil }, readRoutes)
	readRoutes["selected"] = read.From("missing")
	engine := newEngine(t, config)
	result, err := engine.Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "route", Attributes: map[string]json.RawMessage{"value": json.RawMessage(`"original"`)}})
	if err != nil || result.Memories[0].Ref.Partition.Layer != "other" || string(result.Memories[0].Attributes["value"]) != `"original"` {
		t.Fatalf("selector changed request or route map not copied: %+v, %v", result, err)
	}
	if result.Branches[0].Name != "default" || result.Branches[0].Status != memory.BranchSkipped {
		t.Fatal("unselected write route not reported")
	}
	recalled, err := engine.Recall(context.Background(), memory.Query{Scope: testScope()})
	if err != nil || len(recalled.Candidates) != 1 || recalled.Branches[1].Status != memory.BranchSkipped {
		t.Fatalf("read route: %+v, %v", recalled, err)
	}
}

func TestFallbackOnErrorAndInsufficiency(t *testing.T) {
	for _, primary := range []memory.ReadPlan{read.From("missing"), read.From("other")} {
		config := testConfig(t)
		config.ReadPlan = read.Fallback(primary, read.From("facts"), 1)
		engine := newEngine(t, config)
		if _, err := engine.Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "backup"}); err != nil {
			t.Fatal(err)
		}
		result, err := engine.Recall(context.Background(), memory.Query{Scope: testScope()})
		if err != nil || len(result.Candidates) != 1 {
			t.Fatalf("backup did not recover: %+v, %v", result, err)
		}
		if result.Branches[1].Reason != "error" && result.Branches[1].Reason != "insufficient_results" {
			t.Fatal("fallback trigger missing")
		}
		if result.Branches[0].Err != nil && !errors.Is(result.Branches[0].Err, memory.ErrNotFound) {
			t.Fatal("original error lost")
		}
	}
}

func TestFallbackValidatesDistinctVisibleCandidates(t *testing.T) {
	config := testConfig(t)
	primary := memory.ReadPlanFunc(func(ctx context.Context, registry memory.Registry, query memory.Query) (memory.RecallResult, error) {
		result, err := read.From("facts").ExecuteRead(ctx, registry, query)
		c := result.Candidates[0]
		foreign := c
		foreign.Memory = c.Memory.Clone()
		foreign.Memory.Ref.Partition.Scope.OwnerID = "bob"
		result.Candidates = append(result.Candidates, c, foreign)
		return result, err
	})
	config.WritePlan = write.Parallel(2, write.Required("facts", write.To("facts")), write.Required("other", write.To("other")))
	config.ReadPlan = read.Fallback(primary, read.From("other"), 2)
	engine := newEngine(t, config)
	if _, err := engine.Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "first"}); err != nil {
		t.Fatal(err)
	}
	// A second backup record makes only the backup sufficient.
	secondConfig := config
	secondConfig.WritePlan = write.To("other")
	if _, err := newEngine(t, secondConfig).Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "second"}); err != nil {
		t.Fatal(err)
	}
	result, err := engine.Recall(context.Background(), memory.Query{Scope: testScope()})
	if err != nil || len(result.Candidates) != 2 || result.Branches[0].Count != 1 || result.Branches[1].Reason != "insufficient_results" {
		t.Fatalf("invalid candidates counted as sufficient: %+v, %v", result, err)
	}
	for _, c := range result.Candidates {
		if c.Memory.Ref.Partition.Layer != "other" {
			t.Fatal("recovered fallback must replace primary candidates")
		}
	}
}

func TestFallbackErrorsRemainInspectable(t *testing.T) {
	config := testConfig(t)
	firstErr, secondErr := errors.New("primary unavailable"), errors.New("backup interrupted")
	config.ReadPlan = read.Fallback(
		memory.ReadPlanFunc(func(context.Context, memory.Registry, memory.Query) (memory.RecallResult, error) {
			return memory.RecallResult{}, firstErr
		}),
		memory.ReadPlanFunc(func(ctx context.Context, registry memory.Registry, query memory.Query) (memory.RecallResult, error) {
			result, _ := read.From("facts").ExecuteRead(ctx, registry, query)
			return result, secondErr
		}), 1)
	engine := newEngine(t, config)
	if _, err := engine.Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "partial"}); err != nil {
		t.Fatal(err)
	}
	result, err := engine.Recall(context.Background(), memory.Query{Scope: testScope()})
	if !errors.Is(err, firstErr) || !errors.Is(err, secondErr) || len(result.Candidates) != 1 || result.Branches[1].Status != memory.BranchPartial {
		t.Fatalf("failed fallback lost error or partial data: %+v, %v", result, err)
	}
}

func TestFallbackDoesNotRunBackupAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	config := testConfig(t)
	called := false
	config.ReadPlan = read.Fallback(
		memory.ReadPlanFunc(func(context.Context, memory.Registry, memory.Query) (memory.RecallResult, error) {
			cancel()
			return memory.RecallResult{}, context.Canceled
		}),
		memory.ReadPlanFunc(func(context.Context, memory.Registry, memory.Query) (memory.RecallResult, error) {
			called = true
			return memory.RecallResult{}, nil
		}), 1)
	result, err := newEngine(t, config).Recall(ctx, memory.Query{Scope: testScope()})
	if !errors.Is(err, context.Canceled) || called || result.Branches[1].Status != memory.BranchSkipped {
		t.Fatalf("cancellation triggered backup: %+v, %v", result, err)
	}
}

func TestFallbackSkipsBackupWhenPrimaryIsSufficient(t *testing.T) {
	config := testConfig(t)
	called := false
	config.ReadPlan = read.Fallback(read.From("facts"), memory.ReadPlanFunc(func(context.Context, memory.Registry, memory.Query) (memory.RecallResult, error) {
		called = true
		return memory.RecallResult{}, errors.New("must not run")
	}), 1)
	engine := newEngine(t, config)
	if _, err := engine.Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "primary"}); err != nil {
		t.Fatal(err)
	}
	result, err := engine.Recall(context.Background(), memory.Query{Scope: testScope()})
	if err != nil || called || len(result.Candidates) != 1 || result.Branches[1].Status != memory.BranchSkipped {
		t.Fatalf("adequate primary triggered backup: %+v, %v", result, err)
	}
}

func TestInsufficientFallbackResultsAreNotAnOperationalError(t *testing.T) {
	config := testConfig(t)
	config.ReadPlan = read.Fallback(read.From("facts"), read.From("other"), 1)
	result, err := newEngine(t, config).Recall(context.Background(), memory.Query{Scope: testScope()})
	if err != nil || len(result.Candidates) != 0 || result.Branches[1].Reason != "insufficient_results" {
		t.Fatalf("empty stores should be an inspectable miss: %+v, %v", result, err)
	}
}

func TestRouteErrorsPreserveCause(t *testing.T) {
	failure := errors.New("selector unavailable")
	config := testConfig(t)
	config.WritePlan = write.Route(func(context.Context, memory.RememberRequest) (string, error) { return "", failure }, map[string]memory.WritePlan{"facts": write.To("facts")})
	if _, err := newEngine(t, config).Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "must not write"}); !errors.Is(err, failure) {
		t.Fatalf("selector error lost: %v", err)
	}
	config.ReadPlan = read.Route(func(context.Context, memory.Query) (string, error) { return "unknown", nil }, map[string]memory.ReadPlan{"facts": read.From("facts")})
	if _, err := newEngine(t, config).Recall(context.Background(), memory.Query{Scope: testScope()}); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("unknown route not rejected: %v", err)
	}
}

func TestCombinatorInvalidConfiguration(t *testing.T) {
	config := testConfig(t)
	writePlans := []memory.WritePlan{
		write.Sequence(), write.Parallel(0, write.Required("one", write.To("facts"))),
		write.Sequence(write.Required("same", write.To("facts")), write.Required("same", write.To("other"))),
		write.Sequence(write.Required("nil", nil)),
		write.Route(nil, map[string]memory.WritePlan{"one": write.To("facts")}),
		write.Route(func(context.Context, memory.RememberRequest) (string, error) { return "one", nil }, map[string]memory.WritePlan{"one": nil}),
	}
	for _, plan := range writePlans {
		config.WritePlan = plan
		if _, err := newEngine(t, config).Remember(context.Background(), memory.RememberRequest{Scope: testScope(), Content: "must not write"}); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid write plan: %v", err)
		}
	}
	readPlans := []memory.ReadPlan{
		read.Sequence(), read.Parallel(-1, read.Required("one", read.From("facts"))),
		read.Sequence(read.Optional("nil", nil)), read.Fallback(read.From("facts"), read.From("other"), 0),
		read.Fallback(read.From("facts"), read.From("other"), memory.DefaultRecallLimit+1),
		read.Route(nil, nil),
	}
	for _, plan := range readPlans {
		config.ReadPlan = plan
		if _, err := newEngine(t, config).Recall(context.Background(), memory.Query{Scope: testScope()}); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("invalid read plan: %v", err)
		}
	}
}
