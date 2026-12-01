package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/tool"
)

func newTodoMemoryApp(t *testing.T) *App {
	t.Helper()
	workDir := t.TempDir()
	runtime, err := openMemoryRuntimeAt(t.Context(), workDir, filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := runtime.close(); err != nil {
			t.Error(err)
		}
	})
	return &App{Config: config.Config{WorkDir: workDir, Memory: config.MemoryConfig{Enabled: true}, Session: config.SessionConfig{Dir: t.TempDir(), DefaultSession: "main"}}, memory: runtime}
}

func todoSnapshot(t *testing.T, a *App, sessionID, workDir string) (gomemory.Memory, []todoJudgment) {
	t.Helper()
	ref := gomemory.MemoryRef{Partition: gomemory.Partition{Scope: a.memory.scope(workDir, sessionID, workingLayer), Layer: workingLayer}, ID: "todolist"}
	item, err := a.memory.store.Get(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct{ Todos []todoJudgment }
	if err := json.Unmarshal([]byte(item.Content), &payload); err != nil {
		t.Fatal(err)
	}
	return item, payload.Todos
}

func TestRecordTodoSessionMemoryReplacesCurrentSnapshot(t *testing.T) {
	a := newTodoMemoryApp(t)
	a.recordTodoSessionMemory(t.Context(), "main", a.Config.WorkDir, []tool.TodoItem{
		{ID: "1", Content: "First", Status: "in_progress"},
		{ID: "2", Content: "Second", Status: "pending"},
	})
	first, _ := todoSnapshot(t, a, "main", a.Config.WorkDir)
	a.recordTodoSessionMemory(t.Context(), "main", a.Config.WorkDir, []tool.TodoItem{
		{ID: "1", Content: "First", Status: "completed"},
		{ID: "2", Content: "Second", Status: "in_progress"},
	})
	current, todos := todoSnapshot(t, a, "main", a.Config.WorkDir)
	if current.Ref != first.Ref || current.Version != first.Version+1 {
		t.Fatalf("not replaced: first=%+v current=%+v", first, current)
	}
	if len(todos) != 2 || !todos[0].Done || todos[0].Status != "completed" || !todos[0].Valid || todos[1].Status != "in_progress" {
		t.Fatalf("todos=%+v", todos)
	}
	if current.ExpiresAt == nil || !current.ExpiresAt.After(time.Now()) || current.ExpiresAt.After(time.Now().Add(25*time.Hour)) {
		t.Fatalf("expiry=%v", current.ExpiresAt)
	}
	if len(current.Sources) != 1 || current.Sources[0].ID != "main" {
		t.Fatalf("sources=%+v", current.Sources)
	}
	records, err := a.memory.store.List(t.Context(), current.Ref.Partition)
	if err != nil || len(records) != 1 {
		t.Fatalf("records=%+v err=%v", records, err)
	}
	a.recordTodoSessionMemory(t.Context(), "main", a.Config.WorkDir, nil)
	cleared, todos := todoSnapshot(t, a, "main", a.Config.WorkDir)
	if cleared.Version != current.Version+1 || len(todos) != 0 {
		t.Fatalf("not cleared: item=%+v todos=%+v", cleared, todos)
	}
}

func TestRecordTodoSessionMemoryIsolatesSessionAndWorkspace(t *testing.T) {
	a := newTodoMemoryApp(t)
	otherWork := t.TempDir()
	a.recordTodoSessionMemory(t.Context(), "main", a.Config.WorkDir, []tool.TodoItem{{ID: "a", Content: "original workspace", Status: "pending"}})
	a.recordTodoSessionMemory(t.Context(), "other", a.Config.WorkDir, []tool.TodoItem{{ID: "b", Content: "other session", Status: "completed"}})
	a.recordTodoSessionMemory(t.Context(), "main", otherWork, []tool.TodoItem{{ID: "c", Content: "other workspace", Status: "in_progress"}})
	for _, test := range []struct{ session, work, id string }{{"main", a.Config.WorkDir, "a"}, {"other", a.Config.WorkDir, "b"}, {"main", otherWork, "c"}} {
		_, todos := todoSnapshot(t, a, test.session, test.work)
		if len(todos) != 1 || todos[0].ID != test.id {
			t.Fatalf("scope=%+v todos=%+v", test, todos)
		}
	}
}

func TestRecordTodoSessionMemoryLeavesLegacyFileUntouched(t *testing.T) {
	a := newTodoMemoryApp(t)
	path := filepath.Join(a.Config.WorkDir, ".solcode", "solcode.md")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte("old session history must remain unchanged\n")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	a.recordTodoSessionMemory(t.Context(), "", "", []tool.TodoItem{{ID: "1", Content: "new working memory", Status: "pending"}})
	_, todos := todoSnapshot(t, a, "main", a.Config.WorkDir)
	if len(todos) != 1 {
		t.Fatalf("todos=%+v", todos)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != string(original) {
		t.Fatalf("legacy file changed: %q err=%v", data, err)
	}
	a.Config.Memory.Enabled = false
	a.recordTodoSessionMemory(t.Context(), "disabled", a.Config.WorkDir, []tool.TodoItem{{ID: "2", Content: "disabled", Status: "pending"}})
	_, err = a.memory.store.Get(t.Context(), gomemory.MemoryRef{Partition: gomemory.Partition{Scope: a.memory.scope(a.Config.WorkDir, "disabled", workingLayer), Layer: workingLayer}, ID: "todolist"})
	if !errors.Is(err, gomemory.ErrNotFound) {
		t.Fatalf("disabled memory written: %v", err)
	}
}

func TestRecordTodoSessionMemoryCASAcrossConnections(t *testing.T) {
	a := newTodoMemoryApp(t)
	second, err := openMemoryRuntimeAt(t.Context(), a.Config.WorkDir, a.memory.path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.close()
	b := &App{Config: a.Config, memory: second}
	a.recordTodoSessionMemory(t.Context(), "main", a.Config.WorkDir, nil)
	for round := 0; round < 5; round++ {
		start := make(chan struct{})
		var done sync.WaitGroup
		for index, current := range []*App{a, b} {
			done.Add(1)
			go func(index int, current *App) {
				defer done.Done()
				<-start
				current.recordTodoSessionMemory(t.Context(), "main", current.Config.WorkDir, []tool.TodoItem{{ID: "1", Content: "Concurrent update", Status: []string{"pending", "completed"}[index]}})
			}(index, current)
		}
		close(start)
		done.Wait()
	}
	item, todos := todoSnapshot(t, a, "main", a.Config.WorkDir)
	if item.Version != 11 || len(todos) != 1 {
		t.Fatalf("CAS lost a write: version=%d todos=%+v", item.Version, todos)
	}
}

func TestFilterUnimportantSessionFiles(t *testing.T) {
	got := filterUnimportantSessionFiles([]string{"internal/app/app.go", ".solcode/solcode.md", "node_modules/pkg/index.js", "go.sum", "tmp/debug.log", "dist/bundle.min.js", "internal/app/app.go", ""})
	if len(got) != 1 || got[0] != "internal/app/app.go" {
		t.Fatalf("got=%+v", got)
	}
}
