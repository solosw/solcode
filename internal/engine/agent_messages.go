package engine

import (
	"context"
	"fmt"
	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
)

// receiveAgentMessages only runs on the owning conversation loop, never while
// model output or tool calls are in flight. Receipt follows durable checkpoint.
func (e *Engine) receiveAgentMessages(ctx context.Context, cfg agent.AgentConfig, req *RunRequest, messages *[]sdk.MessageParam, workingSet *WorkingSet, usage agent.TokenUsage) (int, error) {
	if e.config.PendingAgentMessages == nil {
		return 0, nil
	}
	pending, err := e.config.PendingAgentMessages(ctx, cfg)
	if err != nil {
		return 0, fmt.Errorf("read agent inbox: %w", err)
	}
	if len(pending) == 0 {
		return 0, nil
	}
	if req.Checkpoint == nil {
		return 0, fmt.Errorf("agent inbox requires a durable conversation checkpoint")
	}
	if e.config.AckAgentMessages == nil {
		return 0, fmt.Errorf("agent inbox acknowledgement is not configured")
	}
	ids := make([]string, 0, len(pending))
	added := 0
	for _, m := range pending {
		text := m.ContextText()
		present := false
		for _, message := range *messages {
			for _, block := range message.Content {
				if block.OfText != nil && block.OfText.Text == text {
					present = true
					break
				}
			}
			if present {
				break
			}
		}
		if !present {
			*messages = append(*messages, sdk.NewUserMessage(sdk.NewTextBlock(text)))
			added++
		}
		ids = append(ids, m.ID)
	}
	if err := req.saveCheckpoint("agent_messages", *messages, workingSet, usage, false); err != nil {
		return 0, fmt.Errorf("persist agent inbox: %w", err)
	}
	if err := e.config.AckAgentMessages(ctx, cfg, ids); err != nil {
		return 0, fmt.Errorf("ack agent inbox: %w", err)
	}
	return added, nil
}
