package app

import (
	"context"
	"fmt"
	"sync"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/scion"
	"github.com/solosw/solcode/internal/tool"
)

// One host subscription per run is enough: a wait for an older subscription
// returns immediately, so replacing the current channel cannot lose a wake.
type workerHostControl struct {
	runner    *nativeSubagentRunner
	cfg       agent.AgentConfig
	scope     *tool.UseContext
	mu        sync.Mutex
	wake      <-chan struct{}
	revision  uint64
	pending   map[string]agent.Message
	persisted map[string]bool
}

func newWorkerHostControl(r *nativeSubagentRunner, cfg agent.AgentConfig) *workerHostControl {
	return &workerHostControl{runner: r, cfg: cfg, scope: &tool.UseContext{SessionID: string(cfg.ID), AgentID: string(cfg.ID), WorkDir: cfg.ProjectWorkDir(), ProjectDir: cfg.ProjectWorkDir(), SwarmID: cfg.SwarmID, WorkspaceMode: cfg.WorkspaceMode}, pending: make(map[string]agent.Message), persisted: make(map[string]bool)}
}
func (c *workerHostControl) saved(cp agent.Checkpoint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, m := range c.pending {
		text := m.ContextText()
		for _, message := range cp.Messages {
			for _, block := range message.Content {
				if block.OfText != nil && block.OfText.Text == text {
					c.persisted[id] = true
				}
			}
		}
	}
}
func (c *workerHostControl) handle(ctx context.Context, frame scion.WorkerFrame) (scion.WorkerFrame, bool, error) {
	switch frame.Kind {
	case "pending_messages":
		if c.runner.pendingMessages == nil {
			return scion.WorkerFrame{}, true, nil
		}
		messages, err := c.runner.pendingMessages(ctx, c.cfg)
		if err != nil {
			return scion.WorkerFrame{}, true, err
		}
		c.mu.Lock()
		for _, m := range messages {
			c.pending[m.ID] = m
		}
		c.mu.Unlock()
		return scion.WorkerFrame{Messages: messages}, true, nil
	case "ack_messages":
		if c.runner.ackMessages == nil {
			return scion.WorkerFrame{}, true, fmt.Errorf("host inbox acknowledgement unavailable")
		}
		c.mu.Lock()
		for _, id := range frame.MessageIDs {
			if !c.persisted[id] {
				c.mu.Unlock()
				return scion.WorkerFrame{}, true, fmt.Errorf("message has no durable checkpoint: %s", id)
			}
		}
		c.mu.Unlock()
		err := c.runner.ackMessages(ctx, c.cfg, frame.MessageIDs)
		if err == nil {
			c.mu.Lock()
			for _, id := range frame.MessageIDs {
				delete(c.pending, id)
				delete(c.persisted, id)
			}
			c.mu.Unlock()
		}
		return scion.WorkerFrame{}, true, err
	case "wait_parent_event":
		if frame.Events == nil {
			return scion.WorkerFrame{}, true, fmt.Errorf("missing event subscription")
		}
		c.mu.Lock()
		wake, revision := c.wake, c.revision
		c.mu.Unlock()
		if frame.Events.Revision != revision || wake == nil {
			return scion.WorkerFrame{}, true, nil
		}
		select {
		case <-wake:
			return scion.WorkerFrame{}, true, nil
		case <-ctx.Done():
			return scion.WorkerFrame{}, true, ctx.Err()
		}
	case "parent_events", "agent_notifications", "parent_questions":
		var source tool.AgentEventSource
		if c.runner.eventSource != nil {
			source = c.runner.eventSource()
		}
		if source == nil {
			return scion.WorkerFrame{}, true, nil
		}
		switch frame.Kind {
		case "parent_events":
			wake, live, questions := source.ParentEvents(c.scope)
			c.mu.Lock()
			if c.revision == 0 || wake != c.wake {
				c.revision++
				c.wake = wake
			}
			revision := c.revision
			c.mu.Unlock()
			return scion.WorkerFrame{Events: &scion.WorkerEvents{Revision: revision, Live: live, Questions: questions}}, true, nil
		case "agent_notifications":
			return scion.WorkerFrame{Notifications: source.DrainAgentNotifications(c.scope)}, true, nil
		case "parent_questions":
			return scion.WorkerFrame{Notifications: source.PendingParentQuestions(ctx, c.scope)}, true, nil
		}
	}
	return scion.WorkerFrame{}, false, nil
}

// The proxy only wakes the worker's owning engine loop. It never runs a model
// or edits conversation messages from its event-wait goroutine.
type workerRemoteEvents struct {
	peer   *scion.WorkerPeer
	cfg    agent.AgentConfig
	cancel context.CancelFunc
	mu     sync.Mutex
	state  scion.WorkerEvents
	wake   chan struct{}
}

var _ tool.AgentEventSource = (*workerRemoteEvents)(nil)

func (r *workerRemoteEvents) request(ctx context.Context, kind string) (scion.WorkerFrame, error) {
	response, err := r.peer.Request(ctx, scion.WorkerFrame{Kind: kind, AgentID: string(r.cfg.ID), RunID: r.cfg.RunID})
	if err != nil {
		r.cancel()
	}
	return response, err
}
func (r *workerRemoteEvents) ParentEvents(*tool.UseContext) (<-chan struct{}, bool, bool) {
	response, err := r.request(r.peer.Context(), "parent_events")
	if err != nil || response.Events == nil {
		return nil, false, false
	}
	state := *response.Events
	r.mu.Lock()
	defer r.mu.Unlock()
	if state.Revision >= r.state.Revision {
		if state.Revision != r.state.Revision {
			r.wake = make(chan struct{})
			wake := r.wake
			go func() {
				_, err := r.peer.Request(r.peer.Context(), scion.WorkerFrame{Kind: "wait_parent_event", AgentID: string(r.cfg.ID), RunID: r.cfg.RunID, Events: &state})
				if err != nil {
					r.cancel()
				}
				close(wake)
			}()
		}
		r.state = state
	}
	return r.wake, r.state.Live, r.state.Questions
}
func (r *workerRemoteEvents) DrainAgentNotifications(*tool.UseContext) []string {
	response, _ := r.request(r.peer.Context(), "agent_notifications")
	return response.Notifications
}
func (r *workerRemoteEvents) PendingParentQuestions(ctx context.Context, _ *tool.UseContext) []string {
	response, _ := r.request(ctx, "parent_questions")
	return response.Notifications
}
