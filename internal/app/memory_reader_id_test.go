package app

import (
	"testing"
	"time"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/tool"
)

func TestAppReadMemoryByIDEnforcesScopeAndVisibility(t *testing.T) {
	app := newMemoryWriterApp(t)
	past := time.Now().Add(-time.Hour)
	cases := []struct {
		name, layer, owner, workdir string
		expired, deleted            bool
		want                        int
	}{
		{name: "own semantic", layer: semanticLayer, owner: "s1", want: 1},
		{name: "own working", layer: workingLayer, owner: "s1", want: 1},
		{name: "foreign semantic", layer: semanticLayer, owner: "s2"},
		{name: "shared project rule", layer: projectLayer, owner: "s2", want: 1},
		{name: "foreign project rule", layer: projectLayer, owner: "s2", workdir: t.TempDir()},
		{name: "foreign working", layer: workingLayer, owner: "s2"},
		{name: "other project", layer: semanticLayer, owner: "s1", workdir: t.TempDir()},
		{name: "expired", layer: semanticLayer, owner: "s1", expired: true},
		{name: "deleted", layer: semanticLayer, owner: "s1", deleted: true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workdir := tc.workdir
			if workdir == "" {
				workdir = app.Config.WorkDir
			}
			id := "lookup-" + tc.name
			record := gomemory.Memory{Ref: gomemory.MemoryRef{Partition: gomemory.Partition{Scope: app.memory.scope(workdir, tc.owner, tc.layer), Layer: tc.layer}, ID: id}, Kind: gomemory.KindFact, Content: "full memory body for " + tc.name, Version: 1, Status: gomemory.StatusActive, RecordedAt: time.Now(), Sources: []gomemory.SourceRef{{ID: tc.owner, Role: "session"}}}
			if tc.expired {
				record.ExpiresAt = &past
			}
			if _, err := app.memory.store.Create(t.Context(), record); err != nil {
				t.Fatal(err)
			}
			if tc.deleted {
				_, err := app.memory.store.Commit(t.Context(), gomemory.ChangeSet{OperationID: "forget-" + id, Partition: record.Ref.Partition, Changes: []gomemory.Change{{Ref: record.Ref, Kind: gomemory.ChangeForget, ExpectedVersion: 1}}})
				if err != nil {
					t.Fatal(err)
				}
			}
			result, err := app.ReadMemory(t.Context(), tool.MemoryReadRequest{ID: id, Query: "deliberately unrelated query", SessionID: "s1", WorkDir: app.Config.WorkDir})
			if err != nil || len(result.Entries) != tc.want {
				t.Fatalf("case %d result=%+v err=%v", i, result, err)
			}
			if tc.want > 0 && (result.Entries[0].ID != id || result.Entries[0].Text != record.Content || result.Entries[0].Tier != tc.layer) {
				t.Fatalf("entry=%+v", result.Entries[0])
			}
		})
	}
	result, err := app.ReadMemory(t.Context(), tool.MemoryReadRequest{ID: "unknown-id", SessionID: "s1"})
	if err != nil || len(result.Entries) != 0 || result.Note == "" {
		t.Fatalf("unknown lookup=%+v err=%v", result, err)
	}
}

func TestAppReadMemoryByIDUsesExplicitCrossSessionConsent(t *testing.T) {
	app := newMemoryWriterApp(t)
	app.Sessions = session.NewManager(session.NewFileStore(t.TempDir()), "s1")
	saved, err := app.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: "completed record from session two", Kind: "event", SessionID: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	current, err := app.Sessions.LoadOrCreate(t.Context(), "s1", app.Config.WorkDir, app.Config.Model)
	if err != nil {
		t.Fatal(err)
	}
	for _, allowed := range []bool{false, true} {
		current.Metadata.CrossSessionMemory = &allowed
		if err := app.Sessions.Save(t.Context(), current); err != nil {
			t.Fatal(err)
		}
		result, err := app.ReadMemory(t.Context(), tool.MemoryReadRequest{ID: saved.ID, SessionID: "s1"})
		if err != nil || (len(result.Entries) > 0) != allowed {
			t.Fatalf("allowed=%v result=%+v err=%v", allowed, result, err)
		}
	}
}

func TestAppProjectMemoryKindsAreStoredAndShared(t *testing.T) {
	app := newMemoryWriterApp(t)
	for _, kind := range []string{"rule", "habit", "preference"} {
		saved, err := app.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: "project convention " + kind, Kind: kind, SessionID: "s2"})
		if err != nil || saved.Kind != kind || saved.Tier != projectLayer {
			t.Fatalf("saved=%+v err=%v", saved, err)
		}
		result, err := app.ReadMemory(t.Context(), tool.MemoryReadRequest{ID: saved.ID, Kind: kind, SessionID: "s1"})
		if err != nil || len(result.Entries) != 1 || result.Entries[0].Kind != kind {
			t.Fatalf("read=%+v err=%v", result, err)
		}
	}
}

func TestAppReadMemoryByIDHonorsKindAndLayerFilter(t *testing.T) {
	app := newMemoryWriterApp(t)
	saved, err := app.WriteMemory(t.Context(), tool.MemoryWriteRequest{Text: "exact persisted project preference", Kind: "preference", SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []tool.MemoryReadRequest{{ID: saved.ID, SessionID: "s1", Scope: "session"}, {ID: saved.ID, SessionID: "s1", Kind: "event"}} {
		result, err := app.ReadMemory(t.Context(), req)
		if err != nil || len(result.Entries) != 0 {
			t.Fatalf("filtered result=%+v err=%v", result, err)
		}
	}
}
