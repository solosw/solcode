package agent

import (
	"context"
	"fmt"
)

// SetMessageResumer installs host configuration refresh, not a model runner.
// Pending idle inboxes are revisited on installation, including after restart.
func (c *Coordinator) SetMessageResumer(refresh func(context.Context, AgentConfig) (AgentConfig, error)) {
	c.mu.Lock()
	c.messageResumer = refresh
	messages, release, err := c.mailboxLocked(context.Background())
	var ids []AgentID
	if err == nil {
		for _, m := range messages {
			if !m.RecipientMain && m.DeliveredAt == nil && m.TargetRunID == "" {
				ids = append(ids, m.RecipientID)
			}
		}
		release()
	}
	c.mu.Unlock()
	for _, id := range ids {
		c.scheduleMessageResume(id)
	}
}

func (c *Coordinator) scheduleMessageResume(id AgentID) {
	c.mu.Lock()
	if c.closed || c.messageResumer == nil || active(c.agents[id]) {
		c.mu.Unlock()
		return
	}
	if c.messageWaking == nil {
		c.messageWaking = map[AgentID]bool{}
	}
	if c.messageWaking[id] {
		c.mu.Unlock()
		return
	}
	c.messageWaking[id] = true
	c.messageWG.Add(1)
	c.mu.Unlock()
	go func() {
		defer c.messageWG.Done()
		defer func() {
			c.mu.Lock()
			delete(c.messageWaking, id)
			again := c.messageWakeAgain[id]
			delete(c.messageWakeAgain, id)
			c.mu.Unlock()
			if again {
				c.scheduleMessageResume(id)
			}
		}()
		ctx := c.messageContext
		c.mu.Lock()
		record, err := c.load(ctx, id)
		if err != nil || record.Archived || record.Status.State != AgentIdle || active(c.agents[id]) || c.closed {
			c.mu.Unlock()
			return
		}
		messages, release, err := c.mailboxLocked(ctx)
		var pendingIDs []string
		if err == nil {
			for _, m := range messages {
				if !m.RecipientMain && m.RecipientID == id && m.DeliveredAt == nil && m.TargetRunID == "" {
					pendingIDs = append(pendingIDs, m.ID)
				}
			}
			release()
		}
		original := record.Config
		refresh := c.messageResumer
		c.mu.Unlock()
		if err != nil || len(pendingIDs) == 0 {
			return
		}
		cfg, err := refresh(ctx, original)
		if err == nil {
			// A host refresh can narrow the original capability ceiling, never reassign
			// identity, ownership, workspace, or the role fixed at creation.
			cfg.ID = original.ID
			cfg.ParentID = original.ParentID
			cfg.ParentSessionID = original.ParentSessionID
			cfg.WorkDir = original.WorkDir
			cfg.ProjectDir = original.ProjectWorkDir()
			cfg.SwarmID = original.SwarmID
			cfg.WorkspaceMode = original.WorkspaceMode
			cfg.WorkspaceBranch = original.WorkspaceBranch
			cfg.WorkspaceBaseCommit = original.WorkspaceBaseCommit
			cfg.Role = original.Role
			cfg.AgentType = original.AgentType
			cfg.AllowedTools = IntersectTools(original.AllowedTools, cfg.AllowedTools)
			if !original.UnlimitedTurns {
				cfg.UnlimitedTurns = false
				if original.MaxTurns > 0 && (cfg.MaxTurns <= 0 || cfg.MaxTurns > original.MaxTurns) {
					cfg.MaxTurns = original.MaxTurns
				}
			}
			cfg.RunID = NewID("run")
			cfg.ExecutionID = NewID("execution")
			cfg.Attempt = 1
			cfg.Detached = true
			cfg.ParentContext = Snapshot{}
			cfg.AcknowledgeInterruption = false
			cfg.messageWakeIDs = pendingIDs
			cfg.Prompt = "Read the queued agent messages and continue the saved conversation."
			_, err = c.Resume(ctx, cfg)
		}
		if err != nil {
			c.recordMessageWakeError(id, err)
		}
	}()
}

// A completed inbox run only schedules newly arrived messages. An unchanged
// inbox cannot cause a model polling loop if a runner failed to consume it.
func (c *Coordinator) scheduleMessagesAfterRun(id AgentID, initial []string) {
	c.mu.Lock()
	if c.closed || c.messageResumer == nil {
		c.mu.Unlock()
		return
	}
	messages, release, err := c.mailboxLocked(c.messageContext)
	pending := false
	if err == nil {
		for _, m := range messages {
			if m.RecipientMain || m.RecipientID != id || m.DeliveredAt != nil || m.TargetRunID != "" {
				continue
			}
			seen := false
			for _, previous := range initial {
				if previous == m.ID {
					seen = true
					break
				}
			}
			if !seen {
				pending = true
				break
			}
		}
		release()
	}
	if pending && c.messageWaking[id] {
		if c.messageWakeAgain == nil {
			c.messageWakeAgain = map[AgentID]bool{}
		}
		c.messageWakeAgain[id] = true
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	if pending {
		c.scheduleMessageResume(id)
	}
}

func (c *Coordinator) recordMessageWakeError(id AgentID, wakeErr error) {
	c.mu.Lock()
	messages, release, err := c.mailboxLocked(context.Background())
	handler := c.messageHandler
	var failed []Message
	if err == nil {
		for _, m := range messages {
			if m.RecipientID == id && !m.RecipientMain && m.DeliveredAt == nil {
				m.WakeError = fmt.Sprintf("resume recipient: %v", wakeErr)
				if c.saveMessageLocked(context.Background(), messages, m) == nil {
					failed = append(failed, m)
				}
			}
		}
		release()
		c.signalLocked()
	}
	c.mu.Unlock()
	if handler != nil {
		for _, m := range failed {
			handler(m)
		}
	}
}
