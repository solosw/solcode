package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
)

func newResolverRuntime(t *testing.T) (*memoryRuntime, gomemory.Scope) {
	t.Helper()
	workDir := t.TempDir()
	runtime, err := openMemoryRuntimeAt(t.Context(), workDir, filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.close() })
	return runtime, runtime.scope(workDir, "current", semanticLayer)
}

func seedResolverFact(t *testing.T, runtime *memoryRuntime, partition gomemory.Partition, id, content, sessionID string) gomemory.Memory {
	t.Helper()
	item, err := runtime.store.Create(t.Context(), gomemory.Memory{
		Ref: gomemory.MemoryRef{Partition: partition, ID: id}, Kind: gomemory.KindFact,
		Content: content, Status: gomemory.StatusActive, Version: 1, RecordedAt: time.Now(),
		Sources: []gomemory.SourceRef{{ID: sessionID, Role: "session"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func resolverDecision(action string, target any, content string) string {
	output, _ := json.Marshal(map[string]any{"decisions": []any{map[string]any{
		"action": action, "draft_index": 0, "target_index": target, "content": content, "reason": "supported by supplied evidence",
	}}})
	return string(output)
}

func TestMemoryResolverCommitsDecisions(t *testing.T) {
	for _, action := range []string{"ADD", "UPDATE", "DELETE", "NOOP"} {
		t.Run(action, func(t *testing.T) {
			runtime, scope := newResolverRuntime(t)
			partition := gomemory.Partition{Scope: scope, Layer: semanticLayer}
			var previous gomemory.Memory
			if action != "ADD" {
				previous = seedResolverFact(t, runtime, partition, "existing", "repository language is Rust", "current")
			}
			draft := gomemory.Draft{Kind: gomemory.KindFact, Content: "repository language is Go", Sources: []gomemory.SourceRef{{ID: "current:2", Role: "completed_turn"}}}
			var target any
			content := "repository language is Go"
			if action != "ADD" {
				target = 0
			}
			if action == "DELETE" || action == "NOOP" {
				content = ""
			}
			calls := 0
			got, err := runtime.resolveFacts(t.Context(), scope, []gomemory.Draft{draft}, "current", false, func(ctx context.Context, prompt string) (string, error) {
				calls++
				return resolverDecision(action, target, content), ctx.Err()
			})
			if err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Fatalf("decision calls = %d", calls)
			}
			if action == "NOOP" {
				if len(got) != 0 {
					t.Fatalf("NOOP returned commit snapshots: %#v", got)
				}
				unchanged, err := runtime.store.Get(t.Context(), previous.Ref)
				if err != nil || unchanged.Version != previous.Version || unchanged.Content != previous.Content {
					t.Fatalf("NOOP changed original: %#v, %v", unchanged, err)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("commit snapshots = %#v", got)
			}
			committed := got[0]
			if action == "ADD" {
				if committed.Version != 1 || committed.Content != draft.Content || committed.Status != gomemory.StatusActive || len(committed.Sources) != 1 || committed.Sources[0].ID != "current:2" {
					t.Fatalf("bad ADD: %#v", committed)
				}
			} else {
				if committed.Ref != previous.Ref || committed.Version != 2 {
					t.Fatalf("lost CAS identity/version: %#v", committed)
				}
				if action == "UPDATE" && (committed.Content != draft.Content || len(committed.Sources) != 2) {
					t.Fatalf("lost UPDATE or provenance: %#v", committed)
				}
				if action == "DELETE" && committed.Status != gomemory.StatusDeleted {
					t.Fatalf("missing DELETE tombstone: %#v", committed)
				}
			}
			persisted, err := runtime.store.Get(t.Context(), committed.Ref)
			if err != nil || persisted.Version != committed.Version || persisted.Status != committed.Status {
				t.Fatalf("snapshot not committed: %#v, %v", persisted, err)
			}
		})
	}
}

func TestMemoryResolverUpdatesChineseFactsWithoutSharedWords(t *testing.T) {
	runtime, scope := newResolverRuntime(t)
	partition := gomemory.Partition{Scope: scope, Layer: semanticLayer}
	previous := seedResolverFact(t, runtime, partition, "color", "用户喜欢红色", "current")
	// Recent unrelated English facts must not crowd out the older Chinese fact.
	for i := 0; i < 30; i++ {
		seedResolverFact(t, runtime, partition, fmt.Sprintf("unrelated-%d", i), fmt.Sprintf("unrelated deployment setting %d", i), "current")
	}
	seedResolverFact(t, runtime, partition, "foreign-color", "用户喜欢蓝色 FOREIGN-SESSION-MARKER", "other")
	draft := gomemory.Draft{Kind: gomemory.KindPreference, Content: "用户喜欢蓝色", Sources: []gomemory.SourceRef{{ID: "current:2", Role: "completed_turn"}}}
	snapshots, err := runtime.resolveFacts(t.Context(), scope, []gomemory.Draft{draft}, "current", false, func(_ context.Context, prompt string) (string, error) {
		if strings.Contains(prompt, "FOREIGN-SESSION-MARKER") {
			t.Fatal("foreign Chinese fact reached resolver")
		}
		_, data, ok := strings.Cut(prompt, "Input data:\n")
		if !ok {
			t.Fatal("missing resolver data")
		}
		var payload struct {
			Existing []struct {
				Index   int
				Content string
			}
		}
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Existing) > semanticCandidateLimit {
			t.Fatal("candidate limit exceeded")
		}
		for _, item := range payload.Existing {
			if item.Content == previous.Content {
				return resolverDecision("UPDATE", item.Index, draft.Content), nil
			}
		}
		t.Fatalf("original Chinese fact missing or altered in model input: %s", data)
		return "", nil
	})
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("Chinese UPDATE snapshots=%#v err=%v", snapshots, err)
	}
	updated := snapshots[0]
	if updated.Ref != previous.Ref || updated.Version != previous.Version+1 || updated.Content != draft.Content || len(updated.Sources) != 2 {
		t.Fatalf("Chinese correction lost identity or provenance: %#v", updated)
	}
	records, err := runtime.store.List(t.Context(), partition)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.VisibleAt(time.Now()) && record.Content == previous.Content {
			t.Fatal("contradictory old Chinese fact still active")
		}
	}
}

func TestMemoryResolverDoesNotExposeUnauthorizedCandidates(t *testing.T) {
	runtime, scope := newResolverRuntime(t)
	partition := gomemory.Partition{Scope: scope, Layer: semanticLayer}
	seedResolverFact(t, runtime, partition, "own", "repository visible-current", "current")
	seedResolverFact(t, runtime, partition, "foreign", "repository FOREIGN-SESSION-MARKER", "other")
	otherProject := partition
	otherProject.Scope.OwnerID = "another-project"
	seedResolverFact(t, runtime, otherProject, "other-project", "repository FOREIGN-PROJECT-MARKER", "current")
	otherLayer := partition
	otherLayer.Layer = proceduralLayer
	seedResolverFact(t, runtime, otherLayer, "procedure", "repository PROCEDURE-MARKER", "current")
	draft := gomemory.Draft{Kind: gomemory.KindFact, Content: "repository new fact", Sources: []gomemory.SourceRef{{ID: "current", Role: "session"}}}
	for _, allowCross := range []bool{false, true} {
		_, err := runtime.resolveFacts(t.Context(), scope, []gomemory.Draft{draft}, "current", allowCross, func(_ context.Context, prompt string) (string, error) {
			if !strings.Contains(prompt, "visible-current") || strings.Contains(prompt, "FOREIGN-PROJECT-MARKER") || strings.Contains(prompt, "PROCEDURE-MARKER") {
				t.Fatalf("incorrect candidate scopes: %s", prompt)
			}
			if strings.Contains(prompt, "FOREIGN-SESSION-MARKER") != allowCross {
				t.Fatalf("cross-session authorization was ignored: allowCross=%v", allowCross)
			}
			return resolverDecision("NOOP", nil, ""), nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestMemoryResolverBoundsCandidatePrompt(t *testing.T) {
	runtime, scope := newResolverRuntime(t)
	partition := gomemory.Partition{Scope: scope, Layer: semanticLayer}
	for i := 0; i < 30; i++ {
		seedResolverFact(t, runtime, partition, fmt.Sprintf("fact-%02d", i), fmt.Sprintf("repository convention number %d", i), "current")
	}
	draft := gomemory.Draft{Kind: gomemory.KindFact, Content: "repository convention"}
	_, err := runtime.resolveFacts(t.Context(), scope, []gomemory.Draft{draft}, "current", false, func(_ context.Context, prompt string) (string, error) {
		_, data, ok := strings.Cut(prompt, "Input data:\n")
		if !ok {
			t.Fatal("missing model input data")
		}
		var payload struct {
			Existing []json.RawMessage `json:"existing"`
		}
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Existing) != semanticCandidateLimit {
			t.Fatalf("existing candidates = %d", len(payload.Existing))
		}
		return resolverDecision("NOOP", nil, ""), nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMemoryResolverRejectsStaleModelDecision(t *testing.T) {
	runtime, scope := newResolverRuntime(t)
	partition := gomemory.Partition{Scope: scope, Layer: semanticLayer}
	previous := seedResolverFact(t, runtime, partition, "existing", "repository language is Rust", "current")
	draft := gomemory.Draft{Kind: gomemory.KindFact, Content: "repository language is Go"}
	got, err := runtime.resolveFacts(t.Context(), scope, []gomemory.Draft{draft}, "current", false, func(_ context.Context, _ string) (string, error) {
		replacement := gomemory.Draft{Kind: gomemory.KindFact, Content: "repository language is Python"}
		_, err := runtime.store.Commit(t.Context(), gomemory.ChangeSet{OperationID: "concurrent-update", Partition: partition, Changes: []gomemory.Change{{
			Ref: previous.Ref, Kind: gomemory.ChangeReplace, ExpectedVersion: previous.Version, Draft: &replacement,
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return resolverDecision("UPDATE", 0, draft.Content), nil
	})
	if !errors.Is(err, store.ErrConflict) || len(got) != 0 {
		t.Fatalf("stale decision should fail CAS: snapshots=%#v err=%v", got, err)
	}
	current, err := runtime.store.Get(t.Context(), previous.Ref)
	if err != nil || current.Content != "repository language is Python" || current.Version != 2 {
		t.Fatalf("stale decision overwrote concurrent update: %#v, %v", current, err)
	}
}

func TestMemoryResolverNeverAppendsOnModelFailure(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprint(invalid), func(t *testing.T) {
			runtime, scope := newResolverRuntime(t)
			draft := gomemory.Draft{Kind: gomemory.KindFact, Content: "repository language is Go"}
			got, err := runtime.resolveFacts(t.Context(), scope, []gomemory.Draft{draft}, "current", false, func(_ context.Context, _ string) (string, error) {
				if invalid {
					return "not JSON", nil
				}
				return "", errors.New("decision service failed")
			})
			if err == nil || len(got) != 0 {
				t.Fatalf("model failure reported success: %#v, %v", got, err)
			}
			records, err := runtime.store.List(t.Context(), gomemory.Partition{Scope: scope, Layer: semanticLayer})
			if err != nil || len(records) != 0 {
				t.Fatalf("model failure appended records: %#v, %v", records, err)
			}
		})
	}
}
