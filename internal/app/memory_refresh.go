package app

import (
	"context"
	"encoding/json"
	"log"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/hook"
	contextmessage "github.com/solosw/solcode/internal/message"
	"github.com/solosw/solcode/internal/session"
)

// A connected App owns one active session. Switching projects or disk sessions
// replaces the snapshot instead of retaining an unbounded history of prompts.
type sessionMemorySnapshot struct{ id, dir, text string }

// SessionStart prepares the stable system suffix. Non-ACP entry points also
// initialize it lazily before the first request.
func (a *App) SessionStart(ctx context.Context, id, workDir string) error {
	_, err := a.sessionStartMemory(ctx, id, workDir)
	return err
}

func (a *App) cachedSessionMemory(id, dir string) string {
	if snapshot := a.sessionMemory.Load(); snapshot != nil && snapshot.id == id && snapshot.dir == dir && a.Config.Memory.Enabled {
		return snapshot.text
	}
	return ""
}

func (a *App) sessionStartMemory(ctx context.Context, id, dir string) (string, error) {
	if a == nil {
		return "", nil
	}
	if dir == "" {
		dir = a.Config.WorkDir
	}
	if snapshot := a.sessionMemory.Load(); snapshot != nil && snapshot.id == id && snapshot.dir == dir {
		return snapshot.text, nil
	}
	text, err := a.projectMemoryContext(ctx, dir)
	if err != nil {
		return "", err
	}
	next := &sessionMemorySnapshot{id: id, dir: dir, text: text}
	for {
		prev := a.sessionMemory.Load()
		if prev != nil && prev.id == id && prev.dir == dir {
			return prev.text, nil
		}
		if a.sessionMemory.CompareAndSwap(prev, next) {
			break
		}
	}
	if a.Hooks.Enabled(hook.EventSessionStart) {
		if _, err := a.Hooks.Run(ctx, hook.Event{Name: hook.EventSessionStart, SessionID: id, AgentID: "main", WorkDir: dir}); err != nil {
			log.Printf("SessionStart hook: %v", err)
		}
	}
	return text, nil
}

// Capture authorization and the runtime for this run, not a later checkpoint.
func (a *App) memoryRefresh(current *session.Session) func(context.Context, []sdk.MessageParam) ([]engine.ContextItem, error) {
	if a == nil || a.memory == nil || !a.Config.Memory.Enabled || current == nil {
		return nil
	}
	snapshot := &App{Config: a.Config, memory: a.memory}
	owner := &session.Session{Metadata: current.Metadata}
	if owner.Metadata.CrossSessionMemory != nil {
		allowed := *owner.Metadata.CrossSessionMemory
		owner.Metadata.CrossSessionMemory = &allowed
	}
	return func(ctx context.Context, messages []sdk.MessageParam) ([]engine.ContextItem, error) {
		query := memoryQueryFromMessages(messages)
		return snapshot.retrieveGomemoryContext(ctx, query, owner)
	}
}

// Use the latest real user input plus recent assistant/tool evidence. Never
// search with injected memory indexes, mode overlays, or private thinking.
func memoryQueryFromMessages(messages []sdk.MessageParam) string {
	var recent []string
	for i := len(messages) - 1; i >= 0; i-- {
		msg := messages[i]
		if contextmessage.IsDynamicContext(msg) {
			continue
		}
		var parts []string
		realUser := false
		for _, block := range msg.Content {
			if block.OfText != nil {
				parts = append(parts, truncateMemoryText(block.OfText.Text, 800))
				realUser = realUser || string(msg.Role) == "user"
			}
			if block.OfToolUse != nil {
				input, _ := json.Marshal(block.OfToolUse.Input)
				parts = append(parts, block.OfToolUse.Name+" "+truncateMemoryText(string(input), 400))
			}
			if block.OfToolResult != nil {
				for _, content := range block.OfToolResult.Content {
					if content.OfText != nil {
						parts = append(parts, truncateMemoryText(content.OfText.Text, 800))
					}
				}
			}
		}
		if len(parts) > 0 && (realUser || len(recent) < 4) {
			recent = append(recent, truncateMemoryText(strings.Join(parts, "\n"), 1200))
		}
		if realUser {
			break
		}
	}
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	return truncateMemoryText(strings.Join(recent, "\n"), 6000)
}
