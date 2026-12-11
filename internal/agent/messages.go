package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Message is a durable control envelope. Acceptance is not task completion.
type Message struct {
	ID                       string     `json:"message_id"`
	SenderID                 AgentID    `json:"sender_id"`
	SenderRunID              string     `json:"sender_run_id,omitempty"`
	SenderSessionID          string     `json:"sender_session_id,omitempty"`
	RecipientID              AgentID    `json:"recipient_id"`
	RecipientSessionID       string     `json:"recipient_session_id,omitempty"`
	RecipientMain            bool       `json:"recipient_main,omitempty"`
	RecipientParentID        AgentID    `json:"recipient_parent_id,omitempty"`
	RecipientParentSessionID string     `json:"recipient_parent_session_id,omitempty"`
	ProjectDir               string     `json:"project_dir"`
	SwarmID                  string     `json:"swarm_id,omitempty"`
	RootID                   AgentID    `json:"root_id,omitempty"`
	RootSessionID            string     `json:"root_session_id,omitempty"`
	TargetRunID              string     `json:"target_run_id,omitempty"`
	Text                     string     `json:"message"`
	CreatedAt                time.Time  `json:"created_at"`
	DeliveredAt              *time.Time `json:"delivered_at,omitempty"`
	DeliveredRunID           string     `json:"delivered_run_id,omitempty"`
	WakeError                string     `json:"wake_error,omitempty"`
}

// ContextText is stable across retries, so a checkpoint saved before its receipt
// can be recognized without injecting the same message into the model twice.
func (m Message) ContextText() string {
	m.DeliveredAt = nil
	m.DeliveredRunID = ""
	m.WakeError = ""
	data, _ := json.Marshal(m)
	return "<agent-message>\n" + string(data) + "\n</agent-message>"
}

// MessageStore keeps mailbox writes independent of transcript checkpoints.
// The coordinator serializes mutations using Store.Acquire on a reserved id.
type MessageStore interface {
	LoadMessages(context.Context) ([]Message, error)
	SaveMessage(context.Context, Message) error
}

// MessageScope comes from authenticated host tool context, never tool arguments.
type MessageScope struct {
	Scope
	RunID   string
	SwarmID string
	Main    bool
}

type SendMessageRequest struct {
	AgentID   AgentID
	RunID     string
	MessageID string
	Message   string
}

func (c *Coordinator) SetMessageHandler(handler func(Message)) {
	c.mu.Lock()
	c.messageHandler = handler
	var pending []Message
	if handler != nil {
		messages, release, err := c.mailboxLocked(context.Background())
		if err == nil {
			pending = orderedMessages(messages, func(m Message) bool { return m.DeliveredAt == nil })
			release()
		}
	}
	c.mu.Unlock()
	for _, m := range pending {
		handler(m)
	}
}

func (c *Coordinator) messageRootLocked(ctx context.Context, r *Record) (AgentID, string) {
	seen := map[AgentID]bool{}
	for r != nil && !seen[r.Config.ID] {
		seen[r.Config.ID] = true
		if r.MessageRootSessionID != "" {
			return r.MessageRootID, r.MessageRootSessionID
		}
		parent, err := c.load(ctx, r.Config.ParentID)
		if err != nil || filepath.Clean(parent.Config.ProjectWorkDir()) != filepath.Clean(r.Config.ProjectWorkDir()) {
			session := r.ForkParentSessionID
			if session == "" {
				session = r.Config.ParentSessionID
			}
			return r.Config.ParentID, session
		}
		r = parent
	}
	return "", ""
}

// mailboxLocked is called under c.mu. Every operation reloads the independent
// mailbox while holding its cross-process lease, avoiding stale cached receipts.
func (c *Coordinator) mailboxLocked(ctx context.Context) (map[string]Message, func(), error) {
	if c.store == nil {
		if c.messages == nil {
			c.messages = map[string]Message{}
		}
		return c.messages, func() {}, nil
	}
	store, ok := c.store.(MessageStore)
	if !ok {
		return nil, nil, fmt.Errorf("agent store does not support persistent messages")
	}
	release, err := c.store.Acquire(ctx, AgentID("__messages"))
	if err != nil {
		return nil, nil, err
	}
	items, err := store.LoadMessages(ctx)
	if err != nil {
		_ = release()
		return nil, nil, err
	}
	messages := make(map[string]Message, len(items))
	for _, m := range items {
		messages[m.ID] = m
	}
	return messages, func() { _ = release() }, nil
}

func (c *Coordinator) saveMessageLocked(ctx context.Context, messages map[string]Message, m Message) error {
	if c.store != nil {
		if err := c.store.(MessageStore).SaveMessage(ctx, m); err != nil {
			return err
		}
	}
	messages[m.ID] = m
	return nil
}

func (c *Coordinator) SendMessage(ctx context.Context, scope MessageScope, req SendMessageRequest) (Message, error) {
	if strings.TrimSpace(req.Message) == "" || len(req.Message) > 64000 {
		return Message{}, fmt.Errorf("message is required (maximum 64000 bytes)")
	}
	if req.MessageID == "" {
		req.MessageID = NewID("message")
	}
	if !ValidID(req.MessageID) {
		return Message{}, fmt.Errorf("invalid message_id")
	}
	if req.AgentID == "" || scope.WorkDir == "" || scope.ParentSessionID == "" {
		return Message{}, fmt.Errorf("recipient and authenticated session scope are required")
	}
	c.mu.Lock()
	m, duplicate, idle, err := c.sendMessageLocked(ctx, scope, req)
	handler := c.messageHandler
	c.mu.Unlock()
	if err != nil {
		return Message{}, err
	}
	if !duplicate {
		if handler != nil {
			handler(m)
		}
		if idle {
			c.scheduleMessageResume(m.RecipientID)
		}
	}
	return m, nil
}

func (c *Coordinator) sendMessageLocked(ctx context.Context, scope MessageScope, req SendMessageRequest) (Message, bool, bool, error) {
	fail := func(err error) (Message, bool, bool, error) { return Message{}, false, false, err }
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if c.closed {
		return fail(fmt.Errorf("subagent coordinator is closed"))
	}
	m := Message{ID: req.MessageID, SenderID: scope.ParentID, SenderSessionID: scope.ParentSessionID, RecipientID: req.AgentID, ProjectDir: filepath.Clean(scope.WorkDir), SwarmID: scope.SwarmID, TargetRunID: req.RunID, Text: req.Message, CreatedAt: time.Now().UTC()}
	var sender *Record
	var err error
	if !scope.Main {
		a := c.agents[scope.ParentID]
		if !active(a) || a.status.RunID != scope.RunID || a.status.State == AgentCancelled || a.record == nil {
			return fail(fmt.Errorf("sender run is not active"))
		}
		sender = a.record
		if err := authorize(sender, scope.Scope); err != nil {
			return fail(err)
		}
		m.SenderRunID = scope.RunID
		m.SwarmID = sender.Config.SwarmID
		if req.AgentID == AgentID("parent") {
			m.RecipientID = sender.Config.ParentID
		}
		if m.RecipientID == "" {
			return fail(fmt.Errorf("sender has no parent"))
		}
	} else if req.AgentID == AgentID("parent") {
		return fail(fmt.Errorf("the main agent has no parent recipient"))
	}
	messages, release, err := c.mailboxLocked(ctx)
	if err != nil {
		return fail(err)
	}
	defer release()
	if previous, ok := messages[m.ID]; ok {
		if previous.SenderID != m.SenderID || previous.SenderRunID != m.SenderRunID || previous.SenderSessionID != m.SenderSessionID || previous.RecipientID != m.RecipientID || previous.ProjectDir != m.ProjectDir || previous.SwarmID != m.SwarmID || previous.Text != m.Text || previous.TargetRunID != m.TargetRunID {
			return fail(fmt.Errorf("message_id already exists with a different envelope"))
		}
		return previous, true, false, nil
	}
	m.RootID, m.RootSessionID = scope.ParentID, scope.ParentSessionID
	if sender != nil {
		m.RootID, m.RootSessionID = c.messageRootLocked(ctx, sender)
	}
	recipient, err := c.load(ctx, m.RecipientID)
	idle := false
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			return fail(err)
		}
		if sender == nil || m.RecipientID != sender.Config.ParentID {
			return fail(fmt.Errorf("recipient not found: %s", m.RecipientID))
		}
		// A root parent is a host session, not a coordinator child record.
		m.RecipientMain = true
		m.RecipientSessionID = sender.Config.ParentSessionID
		if m.TargetRunID != "" {
			return fail(fmt.Errorf("run_id cannot target a host parent session"))
		}
	} else {
		m.RecipientParentID = recipient.Config.ParentID
		m.RecipientParentSessionID = recipient.Config.ParentSessionID
		if err := authorize(recipient, scope.Scope); err != nil {
			return fail(err)
		}
		if m.SwarmID != recipient.Config.SwarmID {
			return fail(fmt.Errorf("recipient is outside the sender's swarm group"))
		}
		root, session := c.messageRootLocked(ctx, recipient)
		if m.SwarmID == "" {
			senderRoot, senderSession := scope.ParentID, scope.ParentSessionID
			if sender != nil {
				senderRoot, senderSession = c.messageRootLocked(ctx, sender)
			}
			if root != senderRoot || session != senderSession {
				return fail(fmt.Errorf("recipient is outside the creation parent/session scope"))
			}
		}
		if err := c.refreshState(ctx, recipient); err != nil {
			return fail(err)
		}
		state := recipient.Status.State
		if recipient.Archived || state == AgentArchived || state == AgentCancelled || state == AgentInterrupted {
			return fail(fmt.Errorf("recipient is archived, cancelled or interrupted"))
		}
		a := c.agents[m.RecipientID]
		if m.TargetRunID != "" && (!active(a) || a.status.State == AgentCancelled || a.status.RunID != m.TargetRunID) {
			return fail(fmt.Errorf("target run is inactive or superseded"))
		}
		idle = state == AgentIdle
	}
	if err := c.saveMessageLocked(ctx, messages, m); err != nil {
		return fail(err)
	}
	c.signalLocked()
	return m, false, idle, nil
}

func orderedMessages(messages map[string]Message, accept func(Message) bool) []Message {
	var out []Message
	for _, m := range messages {
		if accept(m) {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// PendingMessages is called by the host bridge with the recipient's registry id.
func (c *Coordinator) PendingMessages(ctx context.Context, id AgentID, runID string) ([]Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.agents[id]
	if !active(a) || a.status.RunID != runID || a.status.State == AgentCancelled {
		return nil, fmt.Errorf("recipient run is inactive or superseded")
	}
	messages, release, err := c.mailboxLocked(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return orderedMessages(messages, func(m Message) bool {
		return !m.RecipientMain && m.RecipientID == id && m.DeliveredAt == nil && (m.TargetRunID == "" || m.TargetRunID == runID)
	}), nil
}

func (c *Coordinator) ParentMessages(ctx context.Context, scope Scope) ([]Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	messages, release, err := c.mailboxLocked(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return orderedMessages(messages, func(m Message) bool {
		return m.RecipientMain && m.RecipientID == scope.ParentID && m.RecipientSessionID == scope.ParentSessionID && m.ProjectDir == filepath.Clean(scope.WorkDir) && m.DeliveredAt == nil
	}), nil
}

func (c *Coordinator) AckMessages(ctx context.Context, id AgentID, runID string, ids []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.agents[id]
	if !active(a) || a.status.RunID != runID || a.status.State == AgentCancelled {
		return fmt.Errorf("recipient run is inactive or superseded")
	}
	return c.ackMessagesLocked(ctx, ids, runID, func(m Message) bool {
		return !m.RecipientMain && m.RecipientID == id && (m.TargetRunID == "" || m.TargetRunID == runID)
	})
}

func (c *Coordinator) AckParentMessages(ctx context.Context, scope Scope, ids []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ackMessagesLocked(ctx, ids, "", func(m Message) bool {
		return m.RecipientMain && m.RecipientID == scope.ParentID && m.RecipientSessionID == scope.ParentSessionID && m.ProjectDir == filepath.Clean(scope.WorkDir)
	})
}

func (c *Coordinator) ackMessagesLocked(ctx context.Context, ids []string, runID string, accept func(Message) bool) error {
	messages, release, err := c.mailboxLocked(ctx)
	if err != nil {
		return err
	}
	defer release()
	for _, id := range ids {
		m, ok := messages[id]
		if !ok || !accept(m) {
			return fmt.Errorf("message is outside recipient scope: %s", id)
		}
	}
	now := time.Now().UTC()
	for _, id := range ids {
		m := messages[id]
		if m.DeliveredAt != nil {
			continue
		}
		m.DeliveredAt = &now
		m.DeliveredRunID = runID
		m.WakeError = ""
		if err := c.saveMessageLocked(ctx, messages, m); err != nil {
			return err
		}
	}
	c.signalLocked()
	return nil
}

func (c *Coordinator) MessageHistory(ctx context.Context, scope MessageScope, id AgentID) ([]Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var root AgentID
	var session string
	swarm := scope.SwarmID
	if !scope.Main {
		a := c.agents[scope.ParentID]
		if !active(a) || a.status.RunID != scope.RunID || a.status.State == AgentCancelled {
			return nil, fmt.Errorf("sender run is not active")
		}
		if err := authorize(a.record, scope.Scope); err != nil {
			return nil, err
		}
		root, session = c.messageRootLocked(ctx, a.record)
		swarm = a.record.Config.SwarmID
	} else {
		root, session = scope.ParentID, scope.ParentSessionID
	}
	if id == AgentID("parent") && !scope.Main {
		id = scope.ParentID
	}
	if id != scope.ParentID {
		r, err := c.load(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := authorize(r, scope.Scope); err != nil {
			return nil, err
		}
		otherRoot, otherSession := c.messageRootLocked(ctx, r)
		if r.Config.SwarmID != swarm || (swarm == "" && (otherRoot != root || otherSession != session)) {
			return nil, fmt.Errorf("agent is outside message group")
		}
	}
	messages, release, err := c.mailboxLocked(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return orderedMessages(messages, func(m Message) bool {
		return m.ProjectDir == filepath.Clean(scope.WorkDir) && m.SwarmID == swarm && (swarm != "" || (m.RootID == root && m.RootSessionID == session)) && (m.SenderID == id || m.RecipientID == id) && (!m.RecipientMain || m.RecipientSessionID == session)
	}), nil
}
