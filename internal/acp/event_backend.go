package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/solosw/solcode/internal/app"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/trigger"
)

// EventBackend owns timers independently of ACP connections. Detached sessions
// share one worker so simultaneous deadlines cannot load many histories at once.
type EventBackend struct {
	mu  sync.Mutex
	dir string

	slots  map[eventKey]*eventSlot
	wake   chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
	closed bool
	run    func(context.Context, *trigger.Scheduler) error
}
type eventKey struct{ session, workDir, store string }

func keyFor(t trigger.Target) eventKey {
	return eventKey{t.SessionID, filepath.Clean(t.WorkDir), filepath.Clean(t.SessionDir)}
}

type eventSlot struct {
	scheduler       *trigger.Scheduler
	notify          func()
	running, queued bool
}

func (s *Server) UseEventBackend(b *EventBackend) { s.events = b }
func StartEventBackend(ctx context.Context, dir string, cfg config.Config, timeout time.Duration, maxTurns int) (*EventBackend, error) {
	return startEvents(ctx, dir, func(ctx context.Context, s *trigger.Scheduler) error {
		ctx, cancel := conversationContext(ctx, timeout)
		defer cancel()
		return runDetached(ctx, s, cfg, maxTurns, app.New)
	})
}
func startEvents(parent context.Context, dir string, run func(context.Context, *trigger.Scheduler) error) (*EventBackend, error) {
	ctx, cancel := context.WithCancel(parent)
	b := &EventBackend{dir: dir, slots: map[eventKey]*eventSlot{}, wake: make(chan struct{}, 1), done: make(chan struct{}), cancel: cancel, run: run}
	restored, err := trigger.Restore(dir, b.signal)
	if err != nil {
		cancel()
		return nil, err
	}
	for _, s := range restored {
		b.slots[keyFor(s.Target())] = &eventSlot{scheduler: s}
	}
	go b.loop(ctx)
	for _, s := range restored {
		s.Start()
	}
	return b, nil
}
func (b *EventBackend) Active() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pruneLocked()
}
func (b *EventBackend) pruneLocked() bool {
	active := false
	for key, slot := range b.slots {
		if slot.running || slot.scheduler.Active() {
			active = true
		} else if slot.notify == nil {
			delete(b.slots, key)
			slot.scheduler.Close()
		}
	}
	return active
}
func (b *EventBackend) Close() {
	b.mu.Lock()
	b.closed = true
	b.cancel()
	for _, slot := range b.slots {
		slot.scheduler.Close()
	}
	b.mu.Unlock()
	<-b.done
}
func (b *EventBackend) signal(t trigger.Target) {
	b.mu.Lock()
	defer b.mu.Unlock()
	slot := b.slots[keyFor(t)]
	if slot == nil || b.closed {
		return
	}
	if slot.notify != nil {
		slot.notify()
		return
	}
	if !slot.running && !slot.scheduler.Active() {
		delete(b.slots, keyFor(t))
		slot.scheduler.Close()
		return
	}
	slot.queued = true
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

const MethodPostEvent = "_solcode/event"

type PostEventParams struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Name      string `json:"name"`
	Prompt    string `json:"prompt"`
}

func (s *Server) postEvent(ctx context.Context, p PostEventParams) (string, error) {
	b := s.events
	cfg := s.cfg
	if b == nil || !cfg.Session.Enabled || !cfg.Session.Persist || p.SessionID == "" || !filepath.IsAbs(p.Cwd) {
		return "", fmt.Errorf("expected persistent backend, sessionId and absolute cwd")
	}
	applyWorkDir(&cfg, p.Cwd)
	summary, err := session.NewFileStore(cfg.Session.Dir).Summary(ctx, session.SessionID(p.SessionID))
	if err != nil || summary.HasSubagent || !session.SameWorkDir(summary.Metadata.WorkDir, p.Cwd) {
		return "", fmt.Errorf("unknown session in project")
	}
	t := trigger.Target{SessionID: p.SessionID, WorkDir: summary.Metadata.WorkDir, SessionDir: cfg.Session.Dir, Provider: cfg.Provider, Model: cfg.Model, Mode: string(cfg.PermissionMode)}
	if _, err := trigger.NewReadyEvent(t.SessionID, t.WorkDir, "custom", p.Name, p.Prompt); err != nil {
		return "", err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return "", fmt.Errorf("backend stopped")
	}
	key := keyFor(t)
	slot := b.slots[key]
	if slot == nil {
		slot = &eventSlot{scheduler: trigger.NewDurable(b.dir, t, b.signal)}
		b.slots[key] = slot
	}
	b.mu.Unlock()
	return trigger.Schedule(trigger.WithScheduler(ctx, slot.scheduler), "custom", trigger.Spec{Name: p.Name, Prompt: p.Prompt})
}

func (b *EventBackend) attach(t trigger.Target, notify func()) (*trigger.Scheduler, func(), error) {
	key := keyFor(t)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, nil, fmt.Errorf("event backend closed")
	}
	b.pruneLocked()
	slot := b.slots[key]
	if slot == nil {
		slot = &eventSlot{scheduler: trigger.NewDurable(b.dir, t, b.signal)}
		b.slots[key] = slot
	}
	if slot.running || slot.notify != nil {
		return nil, nil, fmt.Errorf("session %q already has an event consumer", t.SessionID)
	}
	slot.notify = notify
	slot.queued = false
	return slot.scheduler, sync.OnceFunc(func() {
		b.mu.Lock()
		slot.notify = nil
		if !slot.scheduler.Active() {
			delete(b.slots, key)
			slot.scheduler.Close()
		}
		b.mu.Unlock()
		b.signal(t)
	}), nil
}
func (b *EventBackend) loop(ctx context.Context) {
	defer close(b.done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.wake:
		}
		b.mu.Lock()
		var batch []*eventSlot
		for _, slot := range b.slots {
			if slot.queued {
				batch = append(batch, slot)
			}
		}
		b.mu.Unlock()
		for _, slot := range batch {
			b.mu.Lock()
			if ctx.Err() != nil {
				b.mu.Unlock()
				return
			}
			front, ready := slot.scheduler.Peek()
			if !slot.queued || slot.notify != nil || !ready {
				b.mu.Unlock()
				continue
			}
			slot.running = true
			slot.queued = false
			b.mu.Unlock()
			err := b.run(ctx, slot.scheduler)
			b.mu.Lock()
			slot.running = false
			t := slot.scheduler.Target()
			if !slot.scheduler.Active() {
				delete(b.slots, keyFor(t))
				slot.scheduler.Close()
			}
			next, more := slot.scheduler.Peek()
			b.mu.Unlock()
			if err != nil {
				log.Printf("detached session %q event: %v", t.SessionID, err)
			}
			if more && (err == nil || next.ID != front.ID) {
				b.signal(t)
			}
		}
	}
}

func runDetached(ctx context.Context, s *trigger.Scheduler, cfg config.Config, maxTurns int, newApp func(config.Config, ...app.Option) (*app.App, error)) error {
	t := s.Target()
	applyWorkDir(&cfg, t.WorkDir)
	if !cfg.Session.Enabled || !cfg.Session.Persist || filepath.Clean(cfg.Session.Dir) != filepath.Clean(t.SessionDir) {
		return fmt.Errorf("persistent session storage changed")
	}
	// A model or mode change can be confirmed after the last scheduled turn.
	path := (&acpSession{id: t.SessionID, cfg: cfg}).configStatePath()
	if raw, err := os.ReadFile(path); err == nil {
		var saved savedSessionConfig
		if err := json.Unmarshal(raw, &saved); err != nil {
			return err
		}
		if !session.SameWorkDir(saved.WorkDir, t.WorkDir) {
			return fmt.Errorf("event configuration project mismatch")
		}
		choices, _ := configModelChoices(cfg)
		found := false
		for _, choice := range choices {
			if choice.Value == saved.Model {
				t.Provider, t.Model = choice.provider, choice.model
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("saved event model unavailable")
		}
		if saved.Mode == permission.ModePlan {
			t.Mode = string(saved.Mode)
		}
		cfg = cfg.WithModelEffort(saved.Effort)
	} else if !os.IsNotExist(err) {
		return err
	}
	if cfg.Provider != t.Provider || cfg.Model != t.Model {
		next, err := selectSessionModel(cfg, t.Provider, t.Model)
		if err != nil {
			return err
		}
		if next.Model != t.Model || t.Provider != "" && next.Provider != t.Provider {
			return fmt.Errorf("original event model unavailable")
		}
		cfg = next
	}
	cfg.Session.DefaultSession = t.SessionID
	// No client can answer permission requests or confirm a mode escalation.
	plan := cfg.PermissionMode == permission.ModePlan || cfg.Permissions.Mode == permission.ModePlan || permission.Mode(t.Mode) == permission.ModePlan
	cfg.PermissionMode = permission.ModeConfirm
	if plan {
		cfg.PermissionMode = permission.ModePlan
	}
	cfg.Permissions.Mode = cfg.PermissionMode
	a, err := newApp(cfg)
	if err != nil {
		return err
	}
	defer a.Close()
	a.Permissions.SetAskFunc(func(string, string) bool { return false })
	id := session.SessionID(t.SessionID)
	if a.Sessions == nil {
		return fmt.Errorf("missing session store")
	}
	if err := a.Sessions.Acquire(ctx, id); err != nil {
		return err
	}
	saved, err := session.NewFileStore(cfg.Session.Dir).Summary(ctx, id)
	if err != nil {
		return err
	}
	if saved.HasSubagent || !session.SameWorkDir(saved.Metadata.WorkDir, t.WorkDir) {
		return fmt.Errorf("event project mismatch")
	}
	detach, err := a.AttachScheduler(t.SessionID, t.WorkDir, func() {}, s)
	if err != nil {
		return err
	}
	defer detach()
	event, ok := a.NextSessionTrigger(t.SessionID, t.WorkDir)
	if !ok || event.Source == "agent" {
		return fmt.Errorf("missing scheduled event")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	result, err := a.RunSessionTrigger(ctx, event, maxTurns)
	if err == nil && result.Error != "" {
		return fmt.Errorf("scheduled turn: %s", result.Error)
	}
	return err
}
