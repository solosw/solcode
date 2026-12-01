package app

import (
	"path/filepath"
	"testing"

	gomemory "github.com/solosw/gomemory"
)

func TestGomemoryRuntimeSeparatesSessionWorkingSetAndPersistsProjectFacts(t *testing.T) {
	workDir := t.TempDir()
	database := filepath.Join(t.TempDir(), "memory.db")
	runtime, err := openMemoryRuntimeAt(t.Context(), workDir, database)
	if err != nil {
		t.Fatal(err)
	}
	workingA := runtime.scope(workDir, "session-a", workingLayer)
	workingB := runtime.scope(workDir, "session-b", workingLayer)
	semantic := runtime.scope(workDir, "session-a", semanticLayer)
	if _, err := runtime.remember(t.Context(), workingLayer, workingA, gomemory.KindRaw, "session A only", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.remember(t.Context(), semanticLayer, semantic, gomemory.KindPreference, "prefers Go", nil, []gomemory.SourceRef{{ID: "session-a", Role: "session"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := runtime.recall(t.Context(), workingLayer, workingB, "session", 5); err != nil || len(got) != 0 {
		t.Fatalf("other session working set leaked: items=%v err=%v", got, err)
	}
	if err := runtime.close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := openMemoryRuntimeAt(t.Context(), workDir, database)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.close()
	got, err := reopened.recall(t.Context(), semanticLayer, semantic, "Go", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Content != "prefers Go" {
		t.Fatalf("semantic persistence failed: %#v", got)
	}
}
