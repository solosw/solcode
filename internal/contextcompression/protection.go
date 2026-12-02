package contextcompression

import (
	sdk "github.com/anthropics/anthropic-sdk-go"
	contextmessage "github.com/solosw/solcode/internal/message"
	"strings"
)

// Keep the latest assistant action and runtime overlays verbatim. User requests
// are compressible once they leave the active assistant/tool exchange.
func substantiveUserMessage(message sdk.MessageParam) bool {
	for _, block := range message.Content {
		if block.OfText == nil {
			return true
		}
		text := strings.TrimSpace(block.OfText.Text)
		if text == "" {
			continue
		}
		switch strings.ToLower(text) {
		case "continue", "继续", "接着来", "继续吧", "go on":
			continue
		}
		if _, _, ok := contextmessage.ParseDynamicContextText(text); ok || legacyHandoff(text) {
			continue
		}
		return true
	}
	return false
}

func legacyHandoff(text string) bool {
	return strings.HasPrefix(text, "Compacted session summary:") || strings.HasPrefix(text, "Compacted project knowledge:")
}

func protectedIndexes(messages []sdk.MessageParam) map[int]bool {
	keep := map[int]bool{}
	overlays := map[string]int{}
	for i, m := range messages {
		for _, b := range m.Content {
			if b.OfText == nil {
				continue
			}
			if kind, _, ok := contextmessage.ParseDynamicContextText(b.OfText.Text); ok && kind != "context-budget" && kind != "efficiency" {
				overlays[kind] = i
			}
			if strings.HasPrefix(b.OfText.Text, "Compacted session summary:") || strings.HasPrefix(b.OfText.Text, "Compacted project knowledge:") {
				keep[i] = true
			}
		}
	}
	for _, i := range overlays {
		keep[i] = true
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != sdk.MessageParamRoleUser {
			continue
		}
		if substantiveUserMessage(messages[i]) {
			keep[i] = true
			break
		}
	}
	if len(messages) > 0 {
		keep[len(messages)-1] = true
	}
	return keep
}
