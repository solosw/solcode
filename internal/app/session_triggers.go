package app

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"path/filepath"
	"sync"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/trigger"
)

type sessionTriggerState struct {
	notify      func()
	cancel      context.CancelCauseFunc
	parentID    agent.AgentID
	attachment  uint64
	claimed     trigger.Event
	dispatching bool
	scheduler   *trigger.Scheduler
	backend     bool
	ready       []trigger.Event
	paused      bool
}

func triggerKey(id, dir string) string { return id + "\x00" + filepath.Clean(dir) }

func (a *App) triggerStateLocked(id, dir string) *sessionTriggerState {
	key := triggerKey(id, dir)
	if state := a.triggerSessions[key]; state != nil {
		return state
	}
	state := &sessionTriggerState{parentID: agent.AgentID(id)}
	if a.triggerSessions == nil {
		a.triggerSessions = map[string]*sessionTriggerState{}
	}
	a.triggerSessions[key] = state
	return state
}

// enqueueReady accepts only data from the scheduler of the current attachment.
// Never interpret the payload as a command, an attachment, or authorization.
func (a *App) enqueueReady(id, dir string, state *sessionTriggerState, attachment uint64, source, name, prompt string) error {
	event, err := trigger.NewReadyEvent(id, dir, source, name, prompt)
	if err != nil {
		return err
	}
	a.triggerMu.Lock()
	if a.triggerSessions[triggerKey(id, dir)] != state || state.attachment != attachment || state.paused || state.notify == nil {
		a.triggerMu.Unlock()
		return fmt.Errorf("session event receiver is detached or paused")
	}
	if len(state.ready) >= 64 {
		a.triggerMu.Unlock()
		return fmt.Errorf("session event queue is full")
	}
	state.ready = append(state.ready, event)
	notify := state.notify
	a.triggerMu.Unlock()
	notify()
	return nil
}

// AttachSessionTriggers gives one host ownership of an in-memory event queue
// and attaches it to the durable agent mailbox. Wakes are hints, never inputs.
func (a *App) AttachSessionTriggers(id, dir string, notify func()) (func(), error) {
	return a.AttachScheduler(id, dir, notify, nil)
}

// AttachScheduler borrows the backend scheduler until detach. The backend owns its timers.
func (a *App) AttachScheduler(id, dir string, notify func(), scheduler *trigger.Scheduler) (func(), error) {
	if id == "" || dir == "" {
		return nil, fmt.Errorf("session id and project directory are required")
	}
	a.triggerMu.Lock()
	state := a.triggerStateLocked(id, dir)
	state.attachment++
	attachment := state.attachment
	state.notify, state.paused = notify, false
	previous := state.scheduler
	if state.backend {
		previous = nil
	}
	state.backend = scheduler != nil
	state.ready = nil
	state.claimed = trigger.Event{}
	if scheduler == nil {
		scheduler = trigger.NewScheduler(dir, func(source, name, prompt string) error {
			return a.enqueueReady(id, dir, state, attachment, source, name, prompt)
		})

	}
	state.scheduler = scheduler
	a.triggerMu.Unlock()
	if previous != nil {
		previous.Close()
	}
	if notify != nil {
		notify()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			a.triggerMu.Lock()
			if a.triggerSessions[triggerKey(id, dir)] != state || state.attachment != attachment {
				a.triggerMu.Unlock()
				return
			}
			delete(a.triggerSessions, triggerKey(id, dir))
			state.notify = nil
			state.ready = nil
			cancel := state.cancel
			backend := state.backend
			a.triggerMu.Unlock()
			if cancel != nil {
				cancel(nil)
			}
			if !backend {
				scheduler.Close()
			}
		})
	}, nil
}

func prepareSessionEvent(ctx context.Context, id, prompt, dir string) (context.Context, string, error) {
	if event, ok := trigger.Current(ctx); ok && event.Source != "user" {
		if event.SessionID != id || event.WorkDir != dir || event.Prompt != prompt {
			return ctx, "", fmt.Errorf("session event does not match its input")
		}
		return ctx, prompt, nil
	}
	ctx, prompt, err := PrepareSwarmPrompt(ctx, prompt, dir)
	if err != nil {
		return ctx, "", err
	}
	ctx = trigger.WithEvent(ctx, trigger.Event{ID: rand.Text(), Source: "user", Name: "input", SessionID: id, WorkDir: dir, Prompt: prompt})
	return ctx, prompt, nil
}

func (a *App) bindSessionTriggers(ctx context.Context, id, dir string) (context.Context, func(), error) {
	ctx, cancel := context.WithCancelCause(ctx)
	a.triggerMu.Lock()
	event, hasEvent := trigger.Current(ctx)
	automatic := hasEvent && event.Source != "user"
	state := a.triggerSessions[triggerKey(id, dir)]
	if automatic && (state == nil || state.claimed != event || !state.dispatching || state.paused) {
		a.triggerMu.Unlock()
		cancel(nil)
		return ctx, func() {}, fmt.Errorf("session event is no longer active")
	}
	if state == nil {
		state = a.triggerStateLocked(id, dir)
	}
	if state.cancel != nil || (!automatic && state.dispatching) {
		a.triggerMu.Unlock()
		cancel(nil)
		return ctx, func() {}, fmt.Errorf("session is already running")
	}
	state.cancel, state.paused = cancel, false
	if !automatic && state.scheduler != nil && state.notify != nil {
		ctx = trigger.WithScheduler(ctx, state.scheduler)
	}
	a.triggerMu.Unlock()
	return ctx, func() {
		cancelled := ctx.Err() != nil
		cancel(nil)
		a.triggerMu.Lock()
		state.cancel = nil
		if cancelled {
			state.paused = true
			state.claimed = trigger.Event{}
			state.ready = nil
		}
		notify, scheduler, backend := state.notify, state.scheduler, state.backend
		a.triggerMu.Unlock()
		if cancelled && scheduler != nil && !backend {
			scheduler.Clear()
		}
		if notify != nil {
			notify()
		}
	}, nil
}

// CancelSessionTriggers stops the active run without acknowledging queued mail.
// A new user run, attachment or message can wake the session again.
func (a *App) CancelSessionTriggers(id, dir string) error {
	a.triggerMu.Lock()
	state := a.triggerSessions[triggerKey(id, dir)]
	var cancel context.CancelCauseFunc
	var scheduler *trigger.Scheduler
	if state != nil {
		state.paused = true
		state.claimed = trigger.Event{}
		state.ready = nil
		scheduler = state.scheduler
		cancel = state.cancel
	}
	a.triggerMu.Unlock()
	if cancel != nil {
		cancel(trigger.ErrUserCancel)
	}
	if scheduler != nil {
		scheduler.Clear()
	}
	return nil
}

func (a *App) NextSessionTrigger(id, dir string) (trigger.Event, bool) {
	a.triggerMu.Lock()
	state := a.triggerSessions[triggerKey(id, dir)]
	if state == nil || state.paused || state.claimed.ID != "" || state.dispatching || state.cancel != nil {
		a.triggerMu.Unlock()
		return trigger.Event{}, false
	}
	if state.backend {
		if event, ok := state.scheduler.Peek(); ok {
			state.claimed = event
			a.triggerMu.Unlock()
			return event, true
		}
	}
	if len(state.ready) > 0 {
		state.claimed = state.ready[0]
		event := state.claimed
		a.triggerMu.Unlock()
		return event, true
	}
	if a.Coordinator == nil {
		a.triggerMu.Unlock()
		return trigger.Event{}, false
	}
	scope := agent.Scope{ParentID: state.parentID, ParentSessionID: id, WorkDir: dir}
	a.triggerMu.Unlock()
	pending, err := a.Coordinator.ParentMessages(context.Background(), scope)
	if err != nil {
		log.Printf("read session agent mailbox: %v", err)
		return trigger.Event{}, false
	}
	if len(pending) == 0 {
		return trigger.Event{}, false
	}
	message := pending[0]
	a.triggerMu.Lock()
	defer a.triggerMu.Unlock()
	if a.triggerSessions[triggerKey(id, dir)] != state || state.paused || state.claimed.ID != "" || state.dispatching || state.cancel != nil {
		return trigger.Event{}, false
	}
	state.claimed = trigger.Event{ID: message.ID, Source: "agent", Name: "message", SessionID: id, WorkDir: dir, Prompt: message.ContextText()}
	return state.claimed, true
}

func (a *App) RunSessionTrigger(ctx context.Context, event trigger.Event, maxTurns int) (result agent.AgentResult, err error) {
	a.triggerMu.Lock()
	state := a.triggerSessions[triggerKey(event.SessionID, event.WorkDir)]
	if state == nil || event.ID == "" || state.claimed != event || state.dispatching || state.cancel != nil || state.paused {
		a.triggerMu.Unlock()
		return result, fmt.Errorf("session event is no longer attached or already dispatched")
	}
	state.dispatching = true
	if event.Source != "agent" && state.backend {
		if err := state.scheduler.Take(event.ID); err != nil {
			state.dispatching = false
			state.claimed = trigger.Event{}
			state.paused = true
			a.triggerMu.Unlock()
			return result, err
		}
	} else if event.Source != "agent" {
		state.ready[0] = trigger.Event{}
		state.ready = state.ready[1:]
	}
	scope := agent.Scope{ParentID: state.parentID, ParentSessionID: event.SessionID, WorkDir: event.WorkDir}
	a.triggerMu.Unlock()
	defer func() {
		a.triggerMu.Lock()
		state.dispatching = false
		if state.claimed == event {
			state.claimed = trigger.Event{}
		}
		if err != nil || result.Error != "" || ctx.Err() != nil {
			state.paused = true
		}
		a.triggerMu.Unlock()
	}()
	ctx = trigger.WithEvent(ctx, event)
	if event.Source != "agent" {
		return a.RunPromptWithSession(ctx, event.SessionID, event.Prompt, event.WorkDir, maxTurns)
	}
	pending, err := a.Coordinator.ParentMessages(ctx, scope)
	if err != nil {
		return result, err
	}
	for _, message := range pending {
		if message.ID == event.ID {
			if event.Prompt != message.ContextText() {
				return result, fmt.Errorf("agent message wake content does not match its mailbox envelope")
			}
			ctx = context.WithValue(ctx, agentMessagePromptKey{}, event.Prompt)
			return a.RunPromptWithSession(ctx, event.SessionID, event.Prompt, event.WorkDir, maxTurns)
		}
	}
	// Another serialized owner may have already checkpointed and acknowledged it.
	return result, nil
}

func (a *App) FailSessionTrigger(event trigger.Event, cause error) {
	a.triggerMu.Lock()
	if state := a.triggerSessions[triggerKey(event.SessionID, event.WorkDir)]; state != nil {
		if state.claimed == event && !state.dispatching {
			state.claimed = trigger.Event{}
			state.paused = cause != nil
		}
	}
	a.triggerMu.Unlock()
	if cause != nil && a.onStatus != nil {
		a.onStatus(fmt.Sprintf("Session event wake failed: %v", cause))
	}
}

func (a *App) closeSessionTriggers() {
	a.triggerMu.Lock()
	states := a.triggerSessions
	a.triggerSessions = nil
	var cancels []context.CancelCauseFunc
	for _, state := range states {
		state.notify = nil
		if state.cancel != nil {
			cancels = append(cancels, state.cancel)
		}
	}
	a.triggerMu.Unlock()
	for _, cancel := range cancels {
		cancel(nil)
	}
	for _, state := range states {
		if state.scheduler != nil && !state.backend {
			state.scheduler.Close()
		}
	}
}
