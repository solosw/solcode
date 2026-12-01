package app

import (
	"context"
	"fmt"
	"strings"
	"unicode"
)

// HandleMemoryCommand handles text submitted through the local user command dispatcher.
// It is deliberately separate from the model-visible memory writer.
func (a *App) HandleMemoryCommand(ctx context.Context, sessionID, workDir, args string) (string, error) {
	args = strings.TrimSpace(args)
	split := strings.IndexFunc(args, unicode.IsSpace)
	if split < 0 || args[:split] != "save-procedure" || strings.TrimSpace(args[split:]) == "" {
		return "Usage: /memory save-procedure <reusable procedure>", nil
	}
	text := strings.TrimSpace(args[split:])
	result, err := a.saveProcedure(ctx, workDir, sessionID, text)
	if err != nil {
		return "", err
	}
	if !result.Stored {
		return "Procedure not stored: " + result.Reason, nil
	}
	return fmt.Sprintf("Procedure saved: %s", result.Text), nil
}
