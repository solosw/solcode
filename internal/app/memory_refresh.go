package app

import (
	"context"
	"encoding/json"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/engine"
	contextmessage "github.com/solosw/solcode/internal/message"
	"github.com/solosw/solcode/internal/session"
)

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
