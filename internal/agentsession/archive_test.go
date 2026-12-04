package agentsession_test

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/agentsession"
	"github.com/solosw/solcode/internal/contextcompression"
	"github.com/solosw/solcode/internal/session"
)

func archivedSnapshot(t *testing.T, evidence string) agent.Snapshot {
	t.Helper()
	archive := contextcompression.New()
	messages := []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(strings.Repeat(evidence, 300))), sdk.NewAssistantMessage(sdk.NewTextBlock(strings.Repeat("completed evidence ", 300))), sdk.NewUserMessage(sdk.NewTextBlock("new task"))}
	if err := archive.Sync(messages); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Compress(contextcompression.Request{Start: "m1", End: "m2", Summary: "completed prior task"}); err != nil {
		t.Fatal(err)
	}
	visible, err := archive.Messages()
	if err != nil {
		t.Fatal(err)
	}
	return agent.Snapshot{Compression: archive, Messages: visible, WorkingSet: json.RawMessage(`{"goal":"current"}`)}
}

func assertArchiveRestores(t *testing.T, snapshot agent.Snapshot, evidence string) {
	t.Helper()
	if snapshot.Compression == nil {
		t.Fatal("missing compression archive")
	}
	if err := snapshot.Compression.Restore("b1", true, 0); err != nil {
		t.Fatal(err)
	}
	restored, err := snapshot.Compression.Messages()
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 3 || !strings.Contains(contextcompression.Text(restored[0]), evidence) {
		t.Fatal("restored history lost source evidence")
	}
}

func TestRecordArchiveStoredOnceAndLegacyArchiveLoads(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "current"
		if legacy {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			store := agentsession.NewFileStore(dir)
			cfg := config()
			snapshot := archivedSnapshot(t, "historical request ")
			record := &agent.Record{Config: cfg, Status: agent.AgentStatus{ID: cfg.ID}, Messages: snapshot.Messages, Compression: snapshot.Compression, Context: []int{0, 1}}
			if legacy {
				meta := *record
				meta.Messages = nil
				data, err := json.Marshal(meta)
				if err != nil {
					t.Fatal(err)
				}
				saved := session.NewSession(session.SessionID(cfg.ID), cfg.WorkDir, cfg.Model)
				saved.Messages = record.Messages
				saved.Subagent = data
				if err := session.NewFileStore(filepath.Join(dir, "subagents")).Save(t.Context(), saved); err != nil {
					t.Fatal(err)
				}
			} else if err := store.Save(t.Context(), record); err != nil {
				t.Fatal(err)
			}
			loaded, err := store.Load(t.Context(), cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(loaded.Context, record.Context) {
				t.Fatal("lost active audit references")
			}
			active, err := loaded.Active(agent.Snapshot{})
			if err != nil {
				t.Fatal(err)
			}
			assertArchiveRestores(t, active, "historical request ")
			if err := store.Save(t.Context(), loaded); err != nil {
				t.Fatal(err)
			}
			saved, err := session.NewFileStore(filepath.Join(dir, "subagents")).Load(t.Context(), session.SessionID(cfg.ID))
			if err != nil {
				t.Fatal(err)
			}
			var meta map[string]json.RawMessage
			if err = json.Unmarshal(saved.Subagent, &meta); err != nil {
				t.Fatal(err)
			}
			if saved.Compression == nil || meta["compression"] != nil {
				t.Fatal("archive must be stored once in the session compression field")
			}
			reloaded, err := store.Load(t.Context(), cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			active, err = reloaded.Active(agent.Snapshot{})
			if err != nil {
				t.Fatal(err)
			}
			assertArchiveRestores(t, active, "historical request ")
		})
	}
}

func TestForkArchivePersistsAndContentIdentityIncludesEvidence(t *testing.T) {
	store := agentsession.NewFileStore(t.TempDir())
	original := archivedSnapshot(t, "first historical request ")
	id, err := store.SaveFork(t.Context(), original)
	if err != nil {
		t.Fatal(err)
	}
	same, err := store.SaveFork(t.Context(), original)
	if err != nil || same != id {
		t.Fatalf("unstable identity: %q %q %v", id, same, err)
	}
	restored, err := store.LoadFork(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	restoredID, err := store.SaveFork(t.Context(), restored)
	if err != nil || restoredID != id {
		t.Fatalf("round trip changed identity: %q %q %v", id, restoredID, err)
	}
	assertArchiveRestores(t, restored, "first historical request ")
	different := archivedSnapshot(t, "different historical request ")
	// The visible fold and working set are identical; only archived evidence differs.
	other, err := store.SaveFork(t.Context(), different)
	if err != nil {
		t.Fatal(err)
	}
	if other == id {
		t.Fatal("different archived evidence collided")
	}
	restored, err = store.LoadFork(t.Context(), other)
	if err != nil {
		t.Fatal(err)
	}
	assertArchiveRestores(t, restored, "different historical request ")
}
