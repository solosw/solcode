package agentsession_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/agentsession"
)

func TestRepeatedSaveForkChecksExistenceWithoutLoadingArchive(t *testing.T) {
	dir := t.TempDir()
	store := agentsession.NewFileStore(dir)
	snapshot := archivedSnapshot(t, "archived evidence ")
	id, err := store.SaveFork(t.Context(), snapshot)
	if err != nil {
		t.Fatal(err)
	}
	// Invalid contents prove the cache check does not read or decode the archive.
	if err := os.WriteFile(filepath.Join(dir, "subagents", "forks", id+".json"), []byte("invalid cached archive"), 0600); err != nil {
		t.Fatal(err)
	}
	same, err := store.SaveFork(t.Context(), snapshot)
	if err != nil || same != id {
		t.Fatalf("cache hit decoded archive: %q %v", same, err)
	}
	if _, err := store.LoadFork(t.Context(), id); err == nil {
		t.Fatal("actual fork loading must still reject invalid archive contents")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.SaveFork(ctx, snapshot); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cache check: %v", err)
	}
}

func TestSaveForkChecksSharedMessageExistenceWithoutLoading(t *testing.T) {
	dir := t.TempDir()
	store := agentsession.NewFileStore(dir)
	shared := sdk.NewUserMessage(sdk.NewTextBlock("shared evidence"))
	if _, err := store.SaveFork(t.Context(), agent.Snapshot{Messages: []sdk.MessageParam{shared}}); err != nil {
		t.Fatal(err)
	}
	messagesDir := filepath.Join(dir, "subagents", "forks", "messages")
	entries, err := os.ReadDir(messagesDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected one shared message file, got %d", len(entries))
	}
	if err := os.WriteFile(filepath.Join(messagesDir, entries[0].Name()), []byte("invalid cached message"), 0600); err != nil {
		t.Fatal(err)
	}
	id, err := store.SaveFork(t.Context(), agent.Snapshot{Messages: []sdk.MessageParam{shared, sdk.NewAssistantMessage(sdk.NewTextBlock("new evidence"))}})
	if err != nil {
		t.Fatalf("shared-message cache hit decoded contents: %v", err)
	}
	if _, err := store.LoadFork(t.Context(), id); err == nil {
		t.Fatal("actual fork loading must still reject invalid message contents")
	}
}
