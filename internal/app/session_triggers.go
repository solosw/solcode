package app

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"sync"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/trigger"
)

type sessionTriggerState struct {
	notify     func()
	cancel     context.CancelFunc
	parentID   agent.AgentID
	attachment uint64
	claimed    string
	paused     bool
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

// AttachSessionTriggers attaches one host to the durable agent mailbox. The host
// receives a wake hint and drains the mailbox only on its serialized prompt loop.
func (a *App) AttachSessionTriggers(id, dir string, notify func()) (func(), error) {
	if id == "" || dir == "" {
		return nil, fmt.Errorf("session id and project directory are required")
	}
	a.triggerMu.Lock()
	state := a.triggerStateLocked(id, dir)
	state.attachment++
	attachment := state.attachment
	state.notify, state.paused = notify, false
	a.triggerMu.Unlock()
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
			cancel := state.cancel
			a.triggerMu.Unlock()
			if cancel != nil {
				cancel()
			}
		})
	}, nil
}

func (a *App) bindSessionTriggers(ctx context.Context, id, dir string) (context.Context, func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	a.triggerMu.Lock()
	state := a.triggerStateLocked(id, dir)
	if state.cancel != nil {
		a.triggerMu.Unlock()
		cancel()
		return ctx, func() {}, fmt.Errorf("session is already running")
	}
	state.cancel, state.paused = cancel, false
	a.triggerMu.Unlock()
	return ctx, func() {
		cancelled := ctx.Err() != nil
		cancel()
		a.triggerMu.Lock()
		state.cancel = nil
		if cancelled {
			state.paused = true
		}
		notify := state.notify
		a.triggerMu.Unlock()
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
	var cancel context.CancelFunc
	if state != nil {
		state.paused = true
		state.claimed = ""
		cancel = state.cancel
	}
	a.triggerMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (a *App) NextSessionTrigger(id, dir string) (trigger.Event, bool) {
	a.triggerMu.Lock()
	state := a.triggerSessions[triggerKey(id, dir)]
	if state == nil || state.paused || state.claimed != "" || state.cancel != nil || a.Coordinator == nil {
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
	if a.triggerSessions[triggerKey(id, dir)] != state || state.paused || state.claimed != "" || state.cancel != nil {
		return trigger.Event{}, false
	}
	state.claimed = message.ID
	return trigger.Event{ID: message.ID, SessionID: id, WorkDir: dir, Prompt: message.ContextText()}, true
}

func (a *App) RunSessionTrigger(ctx context.Context, event trigger.Event, maxTurns int) (result agent.AgentResult, err error) {
	a.triggerMu.Lock()
	state := a.triggerSessions[triggerKey(event.SessionID, event.WorkDir)]
	if state == nil || state.claimed != event.ID {
		a.triggerMu.Unlock()
		return result, fmt.Errorf("agent message wake is no longer attached")
	}
	scope := agent.Scope{ParentID: state.parentID, ParentSessionID: event.SessionID, WorkDir: event.WorkDir}
	a.triggerMu.Unlock()
	defer func() {
		a.triggerMu.Lock()
		if state.claimed == event.ID {
			state.claimed = ""
		}
		if err != nil || result.Error != "" || ctx.Err() != nil {
			state.paused = true
		}
		a.triggerMu.Unlock()
	}()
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
		if state.claimed == event.ID {
			state.claimed = ""
		}
		state.paused = cause != nil
	}
	a.triggerMu.Unlock()
	if cause != nil && a.onStatus != nil {
		a.onStatus(fmt.Sprintf("Agent message wake failed: %v", cause))
	}
}

func (a *App) closeSessionTriggers() {
	a.triggerMu.Lock()
	states := a.triggerSessions
	a.triggerSessions = nil
	var cancels []context.CancelFunc
	for _, state := range states {
		state.notify = nil
		if state.cancel != nil {
			cancels = append(cancels, state.cancel)
		}
	}
	a.triggerMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}
