package local

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	memory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/adapters/sqlite"
	"github.com/solosw/gomemory/consolidate"
	"github.com/solosw/gomemory/embedding"
	"github.com/solosw/gomemory/extract"
	"github.com/solosw/gomemory/store"
	"github.com/solosw/gomemory/write"
)

type testModels struct {
	calls        atomic.Int32
	embeds       atomic.Int32
	extracts     atomic.Int32
	summaries    atomic.Int32
	failEmbed    atomic.Bool
	extractError error
	summaryError error
	onSummary    func(context.Context, consolidate.SummaryRequest) (consolidate.SummaryResult, error)
	onEmbed      func(context.Context, embedding.Request) error
	lastSummary  consolidate.SummaryRequest
}

func (m *testModels) Space(ctx context.Context) (embedding.Space, error) {
	m.calls.Add(1)
	return testSpace(), ctx.Err()
}
func (m *testModels) Embed(ctx context.Context, req embedding.Request) (embedding.Result, error) {
	m.calls.Add(1)
	m.embeds.Add(1)
	if err := ctx.Err(); err != nil {
		return embedding.Result{}, err
	}
	if m.failEmbed.Load() {
		return embedding.Result{}, errors.New("embedding unavailable")
	}
	if m.onEmbed != nil {
		if err := m.onEmbed(ctx, req); err != nil {
			return embedding.Result{}, err
		}
	}
	result := embedding.Result{Space: req.Space, Vectors: make([][]float32, len(req.Texts))}
	for i, text := range req.Texts {
		result.Vectors[i] = []float32{0, 1}
		if strings.Contains(text, "Go") {
			result.Vectors[i] = []float32{1, 0}
		}
	}
	return result, result.ValidateFor(req)
}
func (m *testModels) Extract(ctx context.Context, req extract.Request) (extract.Result, error) {
	m.calls.Add(1)
	m.extracts.Add(1)
	if err := ctx.Err(); err != nil {
		return extract.Result{}, err
	}
	if m.extractError != nil {
		return extract.Result{}, m.extractError
	}
	return extract.Result{Drafts: []memory.Draft{{Kind: memory.KindFact, Content: "fact: " + req.Messages[0].Content, Sources: req.Messages[0].Sources}}}, nil
}
func (m *testModels) Summarize(ctx context.Context, req consolidate.SummaryRequest) (consolidate.SummaryResult, error) {
	m.calls.Add(1)
	m.summaries.Add(1)
	m.lastSummary = req
	if err := ctx.Err(); err != nil {
		return consolidate.SummaryResult{}, err
	}
	if m.summaryError != nil {
		return consolidate.SummaryResult{}, m.summaryError
	}
	if m.onSummary != nil {
		return m.onSummary(ctx, req)
	}
	return consolidate.SummaryResult{Content: "Go summary", Sources: req.Items[0].Sources}, nil
}
func testSpace() embedding.Space {
	return embedding.Space{ID: "test:revision:2:cosine", Dimensions: 2, Metric: embedding.MetricCosine}
}
func testScope(owner string) memory.Scope {
	return memory.Scope{Tenant: "tenant", Namespace: "personal", OwnerType: "user", OwnerID: owner}
}
func testOpen(t *testing.T, path string, models *testModels) *Client {
	t.Helper()
	client, err := Open(context.Background(), Config{Path: path, Models: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	return client
}
func oneRecord(t *testing.T, result memory.WriteResult, err error) memory.Memory {
	t.Helper()
	if err != nil || len(result.Memories) != 1 {
		t.Fatalf("expected one saved record: %+v, %v", result, err)
	}
	return result.Memories[0]
}
func snapshot(record memory.Memory) memory.VersionedRef {
	return memory.VersionedRef{Ref: record.Ref, Version: record.Version}
}

func TestPersistentRoundTripFactsSummaryAndForget(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")
	models := new(testModels)
	client := testOpen(t, path, models)
	scope := testScope("alice")
	rawExpiry := time.Now().Add(3 * time.Hour)
	factExpiry := time.Now().Add(time.Hour)
	summaryExpiry := time.Now().Add(2 * time.Hour)
	saved, err := client.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "I prefer Go", Attributes: map[string]json.RawMessage{"language": json.RawMessage(`"Go"`)}, ExpiresAt: &rawExpiry, Sources: []memory.SourceRef{{ID: "turn-1", Role: "user"}}})
	raw := oneRecord(t, saved, err)
	if raw.Kind != memory.KindRaw || models.extracts.Load() != 0 {
		t.Fatalf("raw path used extraction: %+v", raw)
	}
	saved, err = client.RememberFacts(ctx, memory.RememberRequest{Scope: scope, Content: "Go backends", ExpiresAt: &factExpiry, Sources: []memory.SourceRef{{ID: "turn-2", Role: "user"}}})
	fact := oneRecord(t, saved, err)
	if fact.Kind != memory.KindFact || fact.ExpiresAt == nil || !fact.ExpiresAt.Equal(factExpiry) {
		t.Fatalf("facts or expiry lost: %+v", fact)
	}
	saved, err = client.Summarize(ctx, SummaryRequest{Scope: scope, Sources: []memory.VersionedRef{snapshot(raw), snapshot(fact)}, Instructions: "retain preferences", ExpiresAt: &summaryExpiry})
	summary := oneRecord(t, saved, err)
	if summary.Kind != memory.KindSummary || len(summary.Sources) != 1 || summary.Sources[0].Memory == nil || *summary.Sources[0].Memory != raw.Ref || summary.Sources[0].Version != raw.Version {
		t.Fatalf("summary identity/provenance lost: %+v", summary)
	}
	if summary.ExpiresAt == nil || !summary.ExpiresAt.Equal(factExpiry) {
		t.Fatalf("summary outlives source: %+v", summary)
	}
	if models.lastSummary.MaxOutputTokens != 512 || len(models.lastSummary.Items) != 2 || models.lastSummary.Items[0].Content != raw.Content || models.lastSummary.Items[1].Content != fact.Content {
		t.Fatalf("unexpected summary model input: %+v", models.lastSummary)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	client = testOpen(t, path, new(testModels))
	restored, err := client.Get(ctx, summary.Ref)
	if err != nil || restored.Content != summary.Content || restored.Sources[0].Version != 1 || !restored.ExpiresAt.Equal(factExpiry) {
		t.Fatalf("summary not durable: %+v, %v", restored, err)
	}
	restored, err = client.Get(ctx, raw.Ref)
	if err != nil || string(restored.Attributes["language"]) != `"Go"` || restored.Sources[0].ID != "turn-1" {
		t.Fatalf("raw metadata not durable: %+v, %v", restored, err)
	}
	if _, err := client.Remember(ctx, memory.RememberRequest{Scope: testScope("bob"), Content: "Go private"}); err != nil {
		t.Fatal(err)
	}
	result, err := client.Recall(ctx, memory.Query{Scope: scope, Text: "Go", Limit: 10})
	if err != nil || len(result.Candidates) != 3 {
		t.Fatalf("recall/scope after reopen: %+v, %v", result, err)
	}
	for _, candidate := range result.Candidates {
		if candidate.Memory.Ref.Partition.Scope != scope {
			t.Fatal("cross-scope result")
		}
	}
	saved, err = client.Forget(ctx, snapshot(raw))
	deleted := oneRecord(t, saved, err)
	if deleted.Status != memory.StatusDeleted || deleted.Version != 2 {
		t.Fatalf("not a logical CAS deletion: %+v", deleted)
	}
	if _, err := client.Forget(ctx, snapshot(raw)); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale deletion accepted: %v", err)
	}
	records, err := client.List(ctx, scope)
	if err != nil || len(records) != 3 {
		t.Fatalf("List hid authoritative history: %+v, %v", records, err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	client = testOpen(t, path, new(testModels))
	restored, err = client.Get(ctx, raw.Ref)
	if err != nil || restored.Status != memory.StatusDeleted {
		t.Fatalf("deletion lost after reopen: %+v, %v", restored, err)
	}
	result, err = client.Recall(ctx, memory.Query{Scope: scope, Text: "Go", Limit: 10})
	if err != nil || len(result.Candidates) != 2 {
		t.Fatalf("deleted record remained searchable: %+v, %v", result, err)
	}
	// Source deletion does not implicitly erase existing derived summaries.
	if _, err := client.Get(ctx, summary.Ref); err != nil {
		t.Fatal(err)
	}
}

func TestSummaryChecksEveryInputVersionAtCommit(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "memory.db")
	models := new(testModels)
	client := testOpen(t, path, models)
	scope := testScope("alice")
	result, err := client.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "Go first"})
	first := oneRecord(t, result, err)
	result, err = client.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "Go second"})
	second := oneRecord(t, result, err)
	models.onSummary = func(ctx context.Context, req consolidate.SummaryRequest) (consolidate.SummaryResult, error) {
		other, err := sqlite.Open(ctx, sqlite.Config{Path: path, Space: testSpace()})
		if err != nil {
			return consolidate.SummaryResult{}, err
		}
		defer other.Close()
		draft := memory.Draft{Kind: memory.KindRaw, Content: "concurrently changed"}
		_, err = other.Commit(ctx, memory.ChangeSet{OperationID: "concurrent", Partition: second.Ref.Partition, Changes: []memory.Change{{Ref: second.Ref, Kind: memory.ChangeReplace, ExpectedVersion: second.Version, Draft: &draft}}})
		if err != nil {
			return consolidate.SummaryResult{}, err
		}
		return consolidate.SummaryResult{Content: "Go summary", Sources: req.Items[0].Sources}, nil
	}
	result, err = client.Summarize(ctx, SummaryRequest{Scope: scope, Sources: []memory.VersionedRef{snapshot(first), snapshot(second)}})
	if !errors.Is(err, store.ErrConflict) || len(result.Memories) != 0 {
		t.Fatalf("uncited changed input escaped preconditions: %+v, %v", result, err)
	}
	var processing *write.ProcessingError
	if !errors.As(err, &processing) || !processing.Result.CommitAttempted {
		t.Fatalf("commit receipt not preserved: %v", err)
	}
	records, err := client.List(ctx, scope)
	if err != nil || len(records) != 2 {
		t.Fatalf("stale summary persisted: %+v, %v", records, err)
	}
}

func TestSummaryRejectsInvalidAndInvisibleSourcesBeforeModels(t *testing.T) {
	ctx := context.Background()
	models := new(testModels)
	client := testOpen(t, filepath.Join(t.TempDir(), "memory.db"), models)
	scope := testScope("alice")
	result, err := client.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "Go"})
	record := oneRecord(t, result, err)
	old := time.Now().Add(-time.Hour)
	result, err = client.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "expired", ExpiresAt: &old})
	expired := oneRecord(t, result, err)
	wrongScope := snapshot(record)
	wrongScope.Ref.Partition.Scope = testScope("bob")
	wrongLayer := snapshot(record)
	wrongLayer.Ref.Partition.Layer = "other"
	wrongVersion := snapshot(record)
	wrongVersion.Version++
	cases := map[string]SummaryRequest{
		"empty":           {Scope: scope},
		"negative budget": {Scope: scope, Sources: []memory.VersionedRef{snapshot(record)}, MaxOutputTokens: -1},
		"other scope":     {Scope: scope, Sources: []memory.VersionedRef{wrongScope}},
		"other layer":     {Scope: scope, Sources: []memory.VersionedRef{wrongLayer}},
		"stale":           {Scope: scope, Sources: []memory.VersionedRef{wrongVersion}},
		"expired":         {Scope: scope, Sources: []memory.VersionedRef{snapshot(expired)}},
		"duplicate":       {Scope: scope, Sources: []memory.VersionedRef{snapshot(record), snapshot(record)}},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			before := models.calls.Load()
			if _, err := client.Summarize(ctx, req); err == nil {
				t.Fatal("invalid source accepted")
			}
			if models.calls.Load() != before {
				t.Fatal("invalid input reached models")
			}
		})
	}
	result, err = client.Forget(ctx, snapshot(record))
	deleted := oneRecord(t, result, err)
	if _, err = client.Summarize(ctx, SummaryRequest{Scope: scope, Sources: []memory.VersionedRef{snapshot(deleted)}}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("deleted source accepted: %v", err)
	}
}

func TestModelFailureAndEmbeddingPartialSave(t *testing.T) {
	ctx := context.Background()
	models := new(testModels)
	path := filepath.Join(t.TempDir(), "memory.db")
	client := testOpen(t, path, models)
	scope := testScope("alice")
	failure := errors.New("extract failed")
	models.extractError = failure
	result, err := client.RememberFacts(ctx, memory.RememberRequest{Scope: scope, Content: "Go"})
	if !errors.Is(err, failure) || len(result.Memories) != 0 {
		t.Fatalf("extraction failed without rejection: %+v, %v", result, err)
	}
	records, err := client.List(ctx, scope)
	if err != nil || len(records) != 0 {
		t.Fatalf("extraction failure wrote data: %+v, %v", records, err)
	}
	models.failEmbed.Store(true)
	result, err = client.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "Go committed"})
	var processing *write.ProcessingError
	if !errors.As(err, &processing) || len(result.Memories) != 1 || !processing.Result.CommitAttempted {
		t.Fatalf("partial commit lost: %+v, %v", result, err)
	}
	if _, err := client.Get(ctx, result.Memories[0].Ref); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	client = testOpen(t, path, new(testModels))
	records, err = client.List(ctx, scope)
	if err != nil || len(records) != 1 {
		t.Fatalf("committed body not durable: %+v, %v", records, err)
	}
	recalled, err := client.Recall(ctx, memory.Query{Scope: scope, Text: "Go", Limit: 10})
	if err != nil || len(recalled.Candidates) != 0 {
		t.Fatalf("unindexed body reported searchable: %+v, %v", recalled, err)
	}
}

func TestSummaryModelFailuresAndInventedSourcesDoNotWrite(t *testing.T) {
	ctx := context.Background()
	models := new(testModels)
	client := testOpen(t, filepath.Join(t.TempDir(), "memory.db"), models)
	scope := testScope("alice")
	result, err := client.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "Go"})
	record := oneRecord(t, result, err)
	failure := errors.New("summary failed")
	models.summaryError = failure
	if _, err := client.Summarize(ctx, SummaryRequest{Scope: scope, Sources: []memory.VersionedRef{snapshot(record)}}); !errors.Is(err, failure) {
		t.Fatalf("summary failure swallowed: %v", err)
	}
	models.summaryError = nil
	cases := map[string][]memory.SourceRef{"empty": nil, "external": {{ID: "invented"}}, "wrong version": {{Memory: &record.Ref, Version: 2}}}
	for name, sources := range cases {
		t.Run(name, func(t *testing.T) {
			models.onSummary = func(context.Context, consolidate.SummaryRequest) (consolidate.SummaryResult, error) {
				return consolidate.SummaryResult{Content: "summary", Sources: sources}, nil
			}
			if _, err := client.Summarize(ctx, SummaryRequest{Scope: scope, Sources: []memory.VersionedRef{snapshot(record)}}); !errors.Is(err, memory.ErrInvalid) {
				t.Fatalf("invented source accepted: %v", err)
			}
		})
	}
	records, err := client.List(ctx, scope)
	if err != nil || len(records) != 1 {
		t.Fatalf("invalid summary persisted: %+v, %v", records, err)
	}
}

func TestCloseAndCanceledOperationsDoNotCallModels(t *testing.T) {
	ctx := context.Background()
	models := new(testModels)
	client := testOpen(t, filepath.Join(t.TempDir(), "memory.db"), models)
	scope := testScope("alice")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	before := models.calls.Load()
	if _, err := client.Remember(canceled, memory.RememberRequest{Scope: scope, Content: "Go"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	ref := memory.MemoryRef{Partition: memory.Partition{Scope: scope, Layer: Layer}, ID: "id"}
	checks := []func() error{
		func() error {
			_, err := client.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "Go"})
			return err
		},
		func() error {
			_, err := client.RememberFacts(ctx, memory.RememberRequest{Scope: scope, Content: "Go"})
			return err
		},
		func() error { _, err := client.Recall(ctx, memory.Query{Scope: scope, Text: "Go"}); return err },
		func() error {
			_, err := client.Summarize(ctx, SummaryRequest{Scope: scope, Sources: []memory.VersionedRef{{Ref: ref, Version: 1}}})
			return err
		},
		func() error { _, err := client.Forget(ctx, memory.VersionedRef{Ref: ref, Version: 1}); return err },
		func() error { _, err := client.Get(ctx, ref); return err },
		func() error { _, err := client.List(ctx, scope); return err },
	}
	for _, check := range checks {
		if err := check(); !errors.Is(err, ErrClosed) {
			t.Fatalf("closed method error: %v", err)
		}
	}
	if models.calls.Load() != before {
		t.Fatal("closed or canceled operations reached models")
	}
}

func TestCloseRejectsNewOperationsWhileInflightModelIsBlocked(t *testing.T) {
	ctx := context.Background()
	models := new(testModels)
	client := testOpen(t, filepath.Join(t.TempDir(), "memory.db"), models)
	scope := testScope("alice")
	started := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	models.onEmbed = func(ctx context.Context, req embedding.Request) error {
		if req.Purpose != embedding.PurposeDocument {
			return errors.New("new query unexpectedly reached the model while closing")
		}
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	written := make(chan error, 1)
	go func() {
		_, err := client.Remember(ctx, memory.RememberRequest{Scope: scope, Content: "Go"})
		written <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("write did not reach model")
	}
	closed := make(chan error, 1)
	go func() { closed <- client.Close() }()

	// Observe admission closing without allowing a future accidental long-held
	// lifecycle lock to hang the test itself. The model is released on failure.
	observed := make(chan struct{})
	observation, cancelObservation := context.WithTimeout(ctx, time.Second)
	defer cancelObservation()
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			if observation.Err() != nil {
				return
			}
			client.mu.Lock()
			closing := client.closing
			client.mu.Unlock()
			if closing {
				close(observed)
				return
			}
			select {
			case <-ticker.C:
			case <-observation.Done():
				return
			}
		}
	}()
	select {
	case <-observed:
	case <-observation.Done():
		t.Fatal("Close did not close admission promptly")
	}
	before := models.calls.Load()
	for _, method := range []struct {
		name string
		call func(context.Context) error
	}{
		{"Recall", func(ctx context.Context) error {
			_, err := client.Recall(ctx, memory.Query{Scope: scope, Text: "Go"})
			return err
		}},
		{"List", func(ctx context.Context) error { _, err := client.List(ctx, scope); return err }},
	} {
		requestContext, cancelRequest := context.WithTimeout(ctx, 40*time.Millisecond)
		returned := make(chan error, 1)
		go func() { returned <- method.call(requestContext) }()
		select {
		case err := <-returned:
			if !errors.Is(err, ErrClosed) && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s during Close: %v", method.name, err)
			}
		case <-time.After(250 * time.Millisecond):
			cancelRequest()
			t.Fatalf("%s waited for the blocked model despite request deadline", method.name)
		}
		cancelRequest()
	}
	if models.calls.Load() != before {
		t.Fatal("new operation contacted a model while closing")
	}
	select {
	case err := <-closed:
		t.Fatalf("Close did not wait for admitted write: %v", err)
	default:
	}

	// Concurrent closers share completion rather than closing the database under
	// the active writer or returning before the first Close finishes.
	otherCloses := make(chan error, 2)
	go func() { otherCloses <- client.Close() }()
	go func() { otherCloses <- client.Close() }()
	close(release)
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("in-flight write did not finish")
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not finish")
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-otherCloses:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("concurrent Close did not finish")
		}
	}
}

func TestCloseWaitsForInflightWrite(t *testing.T) {
	ctx := context.Background()
	models := new(testModels)
	client := testOpen(t, filepath.Join(t.TempDir(), "memory.db"), models)
	started := make(chan struct{})
	release := make(chan struct{})
	models.onEmbed = func(ctx context.Context, _ embedding.Request) error {
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	written := make(chan error, 1)
	go func() {
		_, err := client.Remember(ctx, memory.RememberRequest{Scope: testScope("alice"), Content: "Go"})
		written <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("write did not reach model")
	}
	closed := make(chan error, 1)
	go func() { closed <- client.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close raced in-flight model/store operation: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("write stalled")
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("close stalled")
	}
}
