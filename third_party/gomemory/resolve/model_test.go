package resolve_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/inmemory"
	"github.com/solosw/gomemory/extract"
	"github.com/solosw/gomemory/resolve"
	"github.com/solosw/gomemory/store"
	"github.com/solosw/gomemory/write"
)

func modelRequest() resolve.Request {
	p := memory.Partition{Scope: memory.Scope{Tenant: "tenant-secret", Namespace: "app", OwnerType: "user", OwnerID: "owner-secret"}, Layer: "facts"}
	return resolve.Request{OperationID: "operation-secret", Partition: p, Drafts: []memory.Draft{{Kind: memory.KindPreference, Content: "I now prefer tea", Sources: []memory.SourceRef{{ID: "new-message", Role: "user"}}, Attributes: map[string]json.RawMessage{"x": json.RawMessage("1")}}}, Existing: []memory.Memory{{Ref: memory.MemoryRef{Partition: p, ID: "fact-secret"}, Kind: memory.KindPreference, Content: "I prefer coffee", Version: 3, Status: memory.StatusActive, Sources: []memory.SourceRef{{ID: "old-message", Role: "user"}}}}}
}
func newModel(t *testing.T, answer string) *resolve.Model {
	t.Helper()
	m, err := resolve.NewModel(resolve.ModelConfig{Decide: func(context.Context, string) (string, error) { return answer, nil }})
	if err != nil {
		t.Fatal(err)
	}
	return m
}
func decision(action string, draft int, target any, content string) map[string]any {
	return map[string]any{"action": action, "draft_index": draft, "target_index": target, "content": content, "reason": "supported by supplied input"}
}
func output(ds ...map[string]any) string {
	b, _ := json.Marshal(map[string]any{"decisions": ds})
	return string(b)
}

func TestModelAllOperationsAndVersionedProvenance(t *testing.T) {
	req := modelRequest()
	req.Existing = append(req.Existing, req.Existing[0].Clone())
	req.Existing[1].Ref.ID = "delete-target"
	req.Existing[1].Version = 7
	source := memory.MemoryRef{Partition: memory.Partition{Scope: req.Partition.Scope, Layer: "episodes"}, ID: "event"}
	req.Drafts[0].Sources = append(req.Drafts[0].Sources, memory.SourceRef{Memory: &source, Version: 2})
	for i := 1; i < 4; i++ {
		req.Drafts = append(req.Drafts, req.Drafts[0].Clone())
	}
	before, _ := json.Marshal(req)
	m := newModel(t, output(decision("NOOP", 3, 0, ""), decision("DELETE", 2, 1, ""), decision("ADD", 0, nil, "I enjoy tea"), decision("UPDATE", 1, 0, "I now prefer tea instead of coffee")))
	result, err := m.Resolve(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := result.Changes.Validate(); err != nil {
		t.Fatal(err)
	}
	if result.Changes.OperationID != req.OperationID || result.Changes.Partition != req.Partition || len(result.Changes.Changes) != 3 || len(result.Skipped) != 1 || result.Skipped[0].Index != 3 {
		t.Fatalf("lost identity/order: %+v", result)
	}
	changes := result.Changes.Changes
	if changes[0].Kind != memory.ChangeCreate || changes[0].ExpectedVersion != 0 || changes[0].Ref.ID == "" || changes[0].Ref == req.Existing[0].Ref {
		t.Fatalf("bad add: %+v", changes[0])
	}
	if changes[1].Kind != memory.ChangeReplace || changes[1].Ref != req.Existing[0].Ref || changes[1].ExpectedVersion != 3 || changes[1].Draft.Kind != memory.KindPreference {
		t.Fatalf("bad update: %+v", changes[1])
	}
	if changes[2].Kind != memory.ChangeForget || changes[2].Ref != req.Existing[1].Ref || changes[2].ExpectedVersion != 7 || changes[2].Draft != nil {
		t.Fatalf("bad delete: %+v", changes[2])
	}
	refs := map[memory.MemoryRef]uint64{}
	for _, p := range result.Changes.Preconditions {
		refs[p.Ref] = p.Version
	}
	if len(refs) != 3 || refs[source] != 2 || refs[req.Existing[0].Ref] != 3 || refs[req.Existing[1].Ref] != 7 {
		t.Fatalf("missing dependencies: %+v", refs)
	}
	if len(changes[1].Draft.Sources) != 3 {
		t.Fatalf("source merge: %+v", changes[1].Draft.Sources)
	}
	for _, s := range changes[1].Draft.Sources {
		if s.Memory != nil && *s.Memory == changes[1].Ref {
			t.Fatal("introduced self-reference")
		}
	}
	after, _ := json.Marshal(req)
	if string(before) != string(after) {
		t.Fatal("caller mutated")
	}
	changes[1].Draft.Attributes["x"][0] = '9'
	changes[1].Draft.Sources[1].Memory.ID = "mutated"
	if string(req.Drafts[1].Attributes["x"]) != "1" || source.ID != "event" {
		t.Fatal("output aliases caller")
	}
}

func TestModelPromptAndNoop(t *testing.T) {
	req := modelRequest()
	when := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	req.Drafts[0].ValidFrom = &when
	req.Existing[0].RecordedAt = when.Add(time.Hour)
	m, err := resolve.NewModel(resolve.ModelConfig{Instructions: "prefer explicit corrections", Decide: func(_ context.Context, prompt string) (string, error) {
		for _, text := range []string{"Required JSON Schema:", "draft_index", "target_index", "event/valid time", "later received", "never delete merely", "prefer explicit corrections", "2020-01-01", "recorded_at"} {
			if !strings.Contains(prompt, text) {
				t.Errorf("prompt missing %q", text)
			}
		}
		for _, secret := range []string{req.OperationID, req.Partition.Scope.Tenant, req.Partition.Scope.OwnerID, req.Existing[0].Ref.ID, "new-message", "old-message"} {
			if strings.Contains(prompt, secret) {
				t.Errorf("identity exposed %q", secret)
			}
		}
		return output(decision("NOOP", 0, 0, "")), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.Resolve(context.Background(), req)
	if err != nil || len(result.Changes.Changes) != 0 || len(result.Skipped) != 1 {
		t.Fatalf("noop became commit: %+v %v", result, err)
	}
}

func TestModelRejectsUntrustedJSON(t *testing.T) {
	valid := output(decision("UPDATE", 0, 0, "supported fact"))
	cases := map[string]string{
		"root null": "null", "array": "[]", "missing": "{}", "null decisions": "{\"decisions\":null}", "empty": "{\"decisions\":[]}",
		"trailing": valid + " {}", "fences": "~~~json\n" + valid + "\n~~~", "unknown root": strings.Replace(valid, "{", "{\"scope\":\"other\",", 1),
		"duplicate key": strings.Replace(valid, "\"action\":", "\"action\":\"ADD\",\"action\":", 1),
		"case folding":  strings.Replace(valid, "\"action\"", "\"Action\"", 1),
	}
	for _, field := range []string{"action", "draft_index", "content", "reason"} {
		d := decision("UPDATE", 0, 0, "supported fact")
		d[field] = nil
		cases["null "+field] = output(d)
		d = decision("UPDATE", 0, 0, "supported fact")
		delete(d, field)
		cases["missing "+field] = output(d)
	}
	for name, mutate := range map[string]func(map[string]any){
		"unknown field": func(d map[string]any) { d["id"] = "forged" }, "negative draft": func(d map[string]any) { d["draft_index"] = -1 }, "draft range": func(d map[string]any) { d["draft_index"] = 1 },
		"float draft": func(d map[string]any) { d["draft_index"] = .5 }, "negative target": func(d map[string]any) { d["target_index"] = -1 }, "target range": func(d map[string]any) { d["target_index"] = 1 },
		"null update target": func(d map[string]any) { d["target_index"] = nil }, "missing target": func(d map[string]any) { delete(d, "target_index") }, "float target": func(d map[string]any) { d["target_index"] = .5 },
		"unknown action": func(d map[string]any) { d["action"] = "MERGE" }, "empty reason": func(d map[string]any) { d["reason"] = " " }, "empty update": func(d map[string]any) { d["content"] = " " },
		"add existing": func(d map[string]any) { d["action"] = "ADD" }, "noop content": func(d map[string]any) { d["action"] = "NOOP" }, "delete content": func(d map[string]any) { d["action"] = "DELETE" },
	} {
		d := decision("UPDATE", 0, 0, "supported fact")
		mutate(d)
		cases[name] = output(d)
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			r, err := newModel(t, answer).Resolve(context.Background(), modelRequest())
			if !errors.Is(err, memory.ErrInvalid) || len(r.Changes.Changes) != 0 {
				t.Fatalf("invalid model output accepted: %+v %v", r, err)
			}
		})
	}
}

func TestModelRejectsDuplicateDraftAndTargetMutations(t *testing.T) {
	req := modelRequest()
	req.Drafts = append(req.Drafts, req.Drafts[0].Clone())
	for name, answer := range map[string]string{
		"duplicate draft": output(decision("ADD", 0, nil, "fact"), decision("NOOP", 0, nil, "")),
		"same target":     output(decision("UPDATE", 0, 0, "fact"), decision("DELETE", 1, 0, "")),
	} {
		t.Run(name, func(t *testing.T) {
			r, err := newModel(t, answer).Resolve(context.Background(), req)
			if !errors.Is(err, memory.ErrInvalid) || len(r.Changes.Changes) != 0 {
				t.Fatalf("accepted ambiguous batch: %+v %v", r, err)
			}
		})
	}
}

func TestModelValidatesInputsBeforeModel(t *testing.T) {
	m, err := resolve.NewModel(resolve.ModelConfig{Decide: func(context.Context, string) (string, error) { t.Fatal("invalid input reached model"); return "", nil }})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*resolve.Request){
		"partition": func(r *resolve.Request) { r.Partition.Scope.Tenant = "" }, "operation": func(r *resolve.Request) { r.OperationID = " " }, "draft": func(r *resolve.Request) { r.Drafts[0].Content = " " },
		"foreign existing": func(r *resolve.Request) { r.Existing[0].Ref.Partition.Layer = "other" }, "version": func(r *resolve.Request) { r.Existing[0].Version = 0 },
		"inactive": func(r *resolve.Request) { r.Existing[0].Status = memory.StatusDeleted }, "expired": func(r *resolve.Request) { past := time.Now().Add(-time.Hour); r.Existing[0].ExpiresAt = &past },
		"duplicate existing": func(r *resolve.Request) { r.Existing = append(r.Existing, r.Existing[0]) }, "empty fact": func(r *resolve.Request) { r.Existing[0].Content = "" },
		"invalid attributes": func(r *resolve.Request) { r.Drafts[0].Attributes["x"] = json.RawMessage("invalid") },
		"foreign source": func(r *resolve.Request) {
			ref := r.Existing[0].Ref
			ref.Partition.Scope.OwnerID = "other"
			r.Drafts[0].Sources = []memory.SourceRef{{Memory: &ref, Version: 3}}
		},
		"source version conflict": func(r *resolve.Request) {
			ref := r.Existing[0].Ref
			r.Drafts[0].Sources = []memory.SourceRef{{Memory: &ref, Version: 1}}
		},
		"invalid existing source": func(r *resolve.Request) {
			ref := r.Existing[0].Ref
			r.Existing[0].Sources = []memory.SourceRef{{Memory: &ref, Version: 0}}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := modelRequest()
			mutate(&req)
			if _, err := m.Resolve(context.Background(), req); !errors.Is(err, memory.ErrInvalid) {
				t.Fatalf("invalid request accepted: %v", err)
			}
		})
	}
	req := modelRequest()
	req.Drafts = nil
	r, err := m.Resolve(context.Background(), req)
	if err != nil || len(r.Changes.Changes) != 0 {
		t.Fatalf("empty drafts: %+v %v", r, err)
	}
	if _, err := resolve.NewModel(resolve.ModelConfig{}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal("nil model accepted")
	}
}

func TestModelCancellationErrorsAndExpiredInputs(t *testing.T) {
	sentinel := errors.New("model transport failure")
	m, _ := resolve.NewModel(resolve.ModelConfig{Decide: func(context.Context, string) (string, error) { return "", sentinel }})
	if _, err := m.Resolve(context.Background(), modelRequest()); !errors.Is(err, sentinel) {
		t.Fatalf("lost model error %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Resolve(ctx, modelRequest()); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	m, _ = resolve.NewModel(resolve.ModelConfig{Decide: func(context.Context, string) (string, error) {
		cancel()
		return output(decision("ADD", 0, nil, "fact")), nil
	}})
	if r, err := m.Resolve(ctx, modelRequest()); !errors.Is(err, context.Canceled) || len(r.Changes.Changes) > 0 {
		t.Fatalf("cancelled result accepted %+v %v", r, err)
	}
	req := modelRequest()
	expiry := time.Now().Add(time.Hour)
	req.Existing[0].ExpiresAt = &expiry
	m, _ = resolve.NewModel(resolve.ModelConfig{Decide: func(context.Context, string) (string, error) {
		expiry = time.Now().Add(-time.Hour)
		return output(decision("ADD", 0, nil, "fact")), nil
	}})
	// Input snapshots are cloned: changing the caller's object cannot alter the
	// snapshot used by the in-flight decision.
	if _, err := m.Resolve(context.Background(), req); err != nil {
		t.Fatalf("caller state leaked into decision: %v", err)
	}
}

func TestModelDeleteNeedsIndependentIncomingSupportAndOverflowRejected(t *testing.T) {
	for _, self := range []bool{false, true} {
		req := modelRequest()
		req.Drafts[0].Sources = nil
		if self {
			ref := req.Existing[0].Ref
			req.Drafts[0].Sources = []memory.SourceRef{{Memory: &ref, Version: 3}}
		}
		if _, err := newModel(t, output(decision("DELETE", 0, 0, ""))).Resolve(context.Background(), req); !errors.Is(err, memory.ErrInvalid) {
			t.Fatalf("unsupported deletion accepted %v", err)
		}
	}
	req := modelRequest()
	req.Existing[0].Version = math.MaxUint64
	if _, err := newModel(t, output(decision("UPDATE", 0, 0, "fact"))).Resolve(context.Background(), req); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("overflow accepted %v", err)
	}
}

func TestModelProposalDoesNotCommitAndCASProtectsAllReadFacts(t *testing.T) {
	req := modelRequest()
	repo := inmemory.New()
	ctx := context.Background()
	req.Existing[0].Version = 1
	if _, err := repo.Create(ctx, req.Existing[0]); err != nil {
		t.Fatal(err)
	}
	proposed, err := newModel(t, output(decision("UPDATE", 0, 0, "tea"))).Resolve(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	current, err := repo.Get(ctx, req.Existing[0].Ref)
	if err != nil || current.Content != "I prefer coffee" {
		t.Fatal("resolver wrote to storage")
	}
	competing := proposed.Changes.Clone()
	competing.OperationID = "concurrent"
	competing.Changes[0].Draft.Content = "water"
	if _, err := repo.Commit(ctx, competing); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Commit(ctx, proposed.Changes); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("CAS failed to reject stale proposal %v", err)
	}
}

func TestModelWorksWithExtractingAndPipeline(t *testing.T) {
	req := modelRequest()
	req.Existing[0].Version = 1
	repo := inmemory.New()
	ctx := context.Background()
	if _, err := repo.Create(ctx, req.Existing[0]); err != nil {
		t.Fatal(err)
	}
	preparer, err := write.Extracting(extract.ExtractorFunc(func(_ context.Context, r extract.Request) (extract.Result, error) {
		if len(r.Existing) != 1 || r.Existing[0].Version != 1 {
			t.Fatalf("existing context missing: %+v", r)
		}
		return extract.Result{Drafts: []memory.Draft{{Kind: memory.KindPreference, Content: r.Messages[0].Content, Sources: r.Messages[0].Sources}}}, nil
	}), "")
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(t, output(decision("UPDATE", 0, 0, "I prefer tea")))
	processor, err := write.NewProcessor(write.ProcessingConfig{Loader: write.ContextLoaderFunc(func(ctx context.Context, r memory.WriteRequest) ([]memory.Memory, error) {
		return repo.List(ctx, memory.Partition{Scope: r.Scope, Layer: r.Layer})
	}), Preparer: preparer, Resolver: m, Committer: repo})
	if err != nil {
		t.Fatal(err)
	}
	result, err := processor.Process(ctx, write.ProcessingRequest{OperationID: req.OperationID, Input: memory.WriteRequest{Layer: req.Partition.Layer, RememberRequest: memory.RememberRequest{Scope: req.Partition.Scope, Content: req.Drafts[0].Content, Kind: req.Drafts[0].Kind, Sources: req.Drafts[0].Sources}}})
	if err != nil || !result.CommitAttempted || len(result.Commit.Outcomes) != 1 || result.Commit.Outcomes[0].Status != store.CommitApplied {
		t.Fatalf("pipeline: %+v %v", result, err)
	}
	record, err := repo.Get(ctx, req.Existing[0].Ref)
	if err != nil || record.Version != 2 || record.Content != "I prefer tea" || len(record.Sources) != 2 {
		t.Fatalf("update lost provenance: %+v %v", record, err)
	}
}

func TestModelAddAlsoDependsOnUnmodifiedExistingFacts(t *testing.T) {
	req := modelRequest()
	req.Existing[0].Version = 1
	repo := inmemory.New()
	ctx := context.Background()
	if _, err := repo.Create(ctx, req.Existing[0]); err != nil {
		t.Fatal(err)
	}
	added, err := newModel(t, output(decision("ADD", 0, nil, "new fact"))).Resolve(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	modified, err := newModel(t, output(decision("UPDATE", 0, 0, "concurrent fact"))).Resolve(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Commit(ctx, modified.Changes); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Commit(ctx, added.Changes); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("unmodified decision dependency not checked: %v", err)
	}
}

func TestModelUpdateRemovesOwnSnapshotSources(t *testing.T) {
	req := modelRequest()
	ref := req.Existing[0].Ref
	req.Drafts[0].Sources = append(req.Drafts[0].Sources, memory.SourceRef{Memory: &ref, Version: 3})
	result, err := newModel(t, output(decision("UPDATE", 0, 0, "updated fact"))).Resolve(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range result.Changes.Changes[0].Draft.Sources {
		if s.Memory != nil && *s.Memory == ref {
			t.Fatal("self reference retained")
		}
	}
	if len(result.Changes.Changes[0].Draft.Sources) != 2 {
		t.Fatal("original provenance lost")
	}
}

func TestModelUpdateMetadataSurvivesReplaceCommit(t *testing.T) {
	now := time.Now().UTC()
	from, until, expiry := now.Add(-24*time.Hour), now.Add(24*time.Hour), now.Add(2*time.Hour)
	earlier, later := now.Add(time.Hour), now.Add(4*time.Hour)
	newFrom, newUntil := now.Add(-time.Hour), now.Add(12*time.Hour)
	for _, tc := range []struct {
		name                                  string
		incomingExpiry, oldExpiry, wantExpiry *time.Time
		explicitValidity                      bool
	}{
		{"unspecified preserves all", nil, &expiry, &expiry, false},
		{"longer incoming cannot extend old TTL", &later, &expiry, &expiry, true},
		{"earlier incoming shortens old TTL", &earlier, &expiry, &earlier, true},
		{"new TTL on unbounded old fact", &earlier, nil, &earlier, false},
		{"both unbounded", nil, nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := modelRequest()
			req.Existing[0].Version = 1
			old := &req.Existing[0]
			old.ValidFrom = &from
			old.ValidUntil = &until
			old.ExpiresAt = tc.oldExpiry
			old.Attributes = map[string]json.RawMessage{"retained": json.RawMessage("true"), "overridden": json.RawMessage("1"), "nullable": json.RawMessage("1")}
			req.Drafts[0].ExpiresAt = tc.incomingExpiry
			req.Drafts[0].Attributes = map[string]json.RawMessage{"overridden": json.RawMessage("2"), "added": json.RawMessage("3"), "nullable": json.RawMessage("null")}
			expectedFrom, expectedUntil := from, until
			if tc.explicitValidity {
				req.Drafts[0].ValidFrom = &newFrom
				req.Drafts[0].ValidUntil = &newUntil
				expectedFrom, expectedUntil = newFrom, newUntil
			}
			original, _ := json.Marshal(req)
			ctx := context.Background()
			repo := inmemory.New()
			if _, err := repo.Create(ctx, *old); err != nil {
				t.Fatal(err)
			}
			proposal, err := newModel(t, output(decision("UPDATE", 0, 0, "updated fact"))).Resolve(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			commit, err := repo.Commit(ctx, proposal.Changes)
			if err != nil || len(commit.Outcomes) != 1 || commit.Outcomes[0].Status != store.CommitApplied {
				t.Fatalf("replace did not commit: %+v %v", commit, err)
			}
			record, err := repo.Get(ctx, old.Ref)
			if err != nil {
				t.Fatal(err)
			}
			if record.Version != 2 || record.Content != "updated fact" || record.ValidFrom == nil || !record.ValidFrom.Equal(expectedFrom) || record.ValidUntil == nil || !record.ValidUntil.Equal(expectedUntil) {
				t.Fatalf("committed validity lost: %+v", record)
			}
			if (record.ExpiresAt == nil) != (tc.wantExpiry == nil) || (record.ExpiresAt != nil && !record.ExpiresAt.Equal(*tc.wantExpiry)) {
				t.Fatalf("committed expiry %v want %v", record.ExpiresAt, tc.wantExpiry)
			}
			if string(record.Attributes["retained"]) != "true" || string(record.Attributes["overridden"]) != "2" || string(record.Attributes["added"]) != "3" || string(record.Attributes["nullable"]) != "null" {
				t.Fatalf("attribute overlay lost: %+v", record.Attributes)
			}
			after, _ := json.Marshal(req)
			if string(original) != string(after) {
				t.Fatal("metadata inheritance mutated input")
			}
			proposed := proposal.Changes.Changes[0].Draft
			*proposed.ValidFrom = now.Add(-100 * time.Hour)
			*proposed.ValidUntil = now.Add(100 * time.Hour)
			if proposed.ExpiresAt != nil {
				*proposed.ExpiresAt = now.Add(100 * time.Hour)
			}
			proposed.Attributes["retained"][0] = 'f'
			proposed.Attributes["overridden"][0] = '9'
			after, _ = json.Marshal(req)
			if string(original) != string(after) {
				t.Fatal("proposed metadata aliases input")
			}
			stored, err := repo.Get(ctx, old.Ref)
			if err != nil {
				t.Fatal(err)
			}
			if !stored.ValidFrom.Equal(expectedFrom) || !stored.ValidUntil.Equal(expectedUntil) || string(stored.Attributes["retained"]) != "true" {
				t.Fatalf("proposal aliases committed metadata: %+v", stored)
			}
			if stored.ExpiresAt != nil && !stored.ExpiresAt.Equal(*tc.wantExpiry) {
				t.Fatal("proposal aliases committed expiry")
			}
		})
	}
}

func TestModelUpdateRejectsInvalidInheritedValidity(t *testing.T) {
	req := modelRequest()
	until := time.Now().Add(time.Hour)
	from := until.Add(time.Hour)
	req.Existing[0].ValidUntil = &until
	req.Drafts[0].ValidFrom = &from
	r, err := newModel(t, output(decision("UPDATE", 0, 0, "updated fact"))).Resolve(context.Background(), req)
	if !errors.Is(err, memory.ErrInvalid) || len(r.Changes.Changes) != 0 {
		t.Fatalf("invalid merged validity accepted: %+v %v", r, err)
	}
}

func TestModelRejectsExistingExpiryDuringGeneration(t *testing.T) {
	req := modelRequest()
	expiry := time.Now().Add(150 * time.Millisecond)
	req.Existing[0].ExpiresAt = &expiry
	called := false
	m, err := resolve.NewModel(resolve.ModelConfig{Decide: func(ctx context.Context, _ string) (string, error) {
		called = true
		timer := time.NewTimer(time.Until(expiry) + 20*time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
		}
		return output(decision("UPDATE", 0, 0, "updated fact")), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.Resolve(context.Background(), req)
	if !called || !errors.Is(err, memory.ErrInvalid) || len(r.Changes.Changes) != 0 || !strings.Contains(err.Error(), "expired during decision") {
		t.Fatalf("fact expired while generating accepted: called=%v %+v %v", called, r, err)
	}
}
