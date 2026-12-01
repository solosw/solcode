package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/gomemory/store"
	"github.com/solosw/solcode/internal/tool"
)

// recordTodoSessionMemory replaces the current session working snapshot after TodoWrite.
func (a *App) recordTodoSessionMemory(ctx context.Context, sessionID, workDir string, todos []tool.TodoItem) {
	if a == nil || a.memory == nil || !a.Config.Memory.Enabled {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		sessionID = a.Config.Session.DefaultSession
	}
	if sessionID == "" {
		sessionID = "main"
	}
	if strings.TrimSpace(workDir) == "" {
		workDir = a.Config.WorkDir
	}
	turn, _ := a.checkpointTurnAndFiles(sessionID, workDir)
	task := storeActiveTurnPrompt(a, sessionID, workDir)
	if task == "" {
		task = "Todolist update"
	}
	judged := a.judgeTodos(ctx, task, todos)
	payload, err := json.Marshal(struct {
		Todos []todoJudgment `json:"todos"`
		Turn  int            `json:"turn"`
	}{Todos: judged, Turn: turn})
	if err != nil {
		jevLog("working todolist not stored: " + err.Error())
		return
	}
	partition := gomemory.Partition{Scope: a.memory.scope(workDir, sessionID, workingLayer), Layer: workingLayer}
	ref := gomemory.MemoryRef{Partition: partition, ID: "todolist"}
	expires := time.Now().Add(24 * time.Hour)
	draft := gomemory.Draft{Kind: gomemory.KindRaw, Content: string(payload), ExpiresAt: &expires, Sources: []gomemory.SourceRef{{ID: sessionID, Role: "session"}}}
	a.memory.writeMu.Lock()
	defer a.memory.writeMu.Unlock()
	// Retry only rejected CAS operations; an uncertain commit must not be replayed.
	for attempt := 0; attempt < 3; attempt++ {
		current, getErr := a.memory.store.Get(ctx, ref)
		change := gomemory.Change{Ref: ref, Kind: gomemory.ChangeCreate, Draft: &draft}
		if getErr == nil {
			change.Kind = gomemory.ChangeReplace
			change.ExpectedVersion = current.Version
		} else if !errors.Is(getErr, gomemory.ErrNotFound) {
			err = getErr
			break
		}
		_, err = a.memory.store.Commit(ctx, gomemory.ChangeSet{OperationID: fmt.Sprintf("todo:%s:%d:%d", sessionID, turn, time.Now().UnixNano()), Partition: partition, Changes: []gomemory.Change{change}})
		if !errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrOutcomeUnknown) {
			break
		}
	}
	if err != nil {
		jevLog("working todolist not stored: " + err.Error())
	}
}

func storeActiveTurnPrompt(a *App, sessionID, workDir string) string {
	checkpoint, err := a.ensureCheckpointStore(sessionID, workDir)
	if err != nil || checkpoint == nil {
		return ""
	}
	turn, _, active := checkpoint.ActiveTurnInfo()
	if !active {
		return ""
	}
	cp, err := checkpoint.Load(turn)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(cp.Prompt)
}

func (a *App) judgeCurrentTodos(ctx context.Context, workDir, task string) []todoJudgment {
	return a.judgeTodos(ctx, task, loadSessionTodos(workDir))
}

func (a *App) judgeTodos(ctx context.Context, task string, todos []tool.TodoItem) []todoJudgment {
	if a == nil || a.jev == nil {
		return snapshotTodosWithoutJev(todos)
	}
	return a.jev.judgeSessionTodos(ctx, task, todos)
}

func (a *App) pruneSessionFiles(ctx context.Context, task string, files []string) []string {
	files = filterUnimportantSessionFiles(files)
	if a == nil || a.jev == nil {
		return files
	}
	return a.jev.screenSessionFiles(ctx, task, files)
}

// checkpointTurnAndFiles resolves the current turn and the files captured across the session.
func (a *App) checkpointTurnAndFiles(sessionID, workDir string) (int, []string) {
	checkpoint, err := a.ensureCheckpointStore(sessionID, workDir)
	if err != nil || checkpoint == nil {
		return -1, nil
	}
	turn, files, active := checkpoint.ActiveTurnInfo()
	if !active {
		if latest, ok := checkpoint.LatestTurn(); ok {
			turn = latest
			files = checkpoint.TurnFiles(latest)
		} else {
			turn = -1
		}
	}
	if all := checkpoint.FilesAllTurns(); len(all) > 0 {
		files = all
	}
	return turn, files
}

func formatMergedTodos(todos []todoJudgment) []string {
	if len(todos) == 0 {
		return nil
	}
	out := make([]string, 0, len(todos))
	for _, todo := range todos {
		mark := "[ ]"
		switch {
		case todo.Done:
			mark = "[✓]"
		case todo.Status == "in_progress":
			mark = "[→]"
		}
		valid := ""
		if !todo.Valid {
			valid = " (invalid)"
		}
		label := strings.TrimSpace(todo.Content)
		if label == "" {
			label = strings.TrimSpace(todo.ID)
		}
		out = append(out, fmt.Sprintf("%s %s%s", mark, label, valid))
	}
	return out
}
