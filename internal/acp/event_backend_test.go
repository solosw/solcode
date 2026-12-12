package acp

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/solosw/solcode/internal/app"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/trigger"
)

type backendEventModel struct{ calls atomic.Int32 }

func (m *backendEventModel) Send(ctx context.Context, r engine.ModelRequest) (engine.ModelResponse, error) {
	e, ok := trigger.Current(ctx)
	if !ok || e.Source != "custom" || !strings.Contains(r.Prompt, "check me") || trigger.Available(ctx) {
		return engine.ModelResponse{}, fmt.Errorf("unexpected input %+v", e)
	}
	m.calls.Add(1)
	return engine.ModelResponse{Text: "background result"}, nil
}
func TestBackendEventsDetached(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprint(restart), func(t *testing.T) {
			c := newACPHarness(t, nil)
			cfg := c.server.cfg
			dir := t.TempDir()
			model := &backendEventModel{}
			result := make(chan error, 2)
			start := func() *EventBackend {
				b, err := startEvents(t.Context(), dir, func(ctx context.Context, s *trigger.Scheduler) error {
					err := runDetached(ctx, s, cfg, 3, func(cfg config.Config, opts ...app.Option) (*app.App, error) {
						a, err := app.New(cfg, opts...)
						if err == nil {
							a.Engine = engine.NewEngine(engine.Config{Model: model})
						}
						return a, err
					})
					result <- err
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			b := start()
			c.server.UseEventBackend(b)
			initializeV2Test(t, c, false)
			created := createV2TestSession(t, c, cfg.WorkDir)
			sess := c.server.getSession(created.SessionID)
			waitFor(t, func() bool { sess.mu.Lock(); defer sess.mu.Unlock(); return sess.backendScheduler != nil })
			sess.mu.Lock()
			scheduler := sess.backendScheduler
			sess.mu.Unlock()
			if _, err := trigger.Schedule(trigger.WithScheduler(t.Context(), scheduler), "custom", trigger.Spec{Name: "later", Prompt: "check me", Cron: "@once 250ms"}); err != nil {
				t.Fatal(err)
			}
			mustCall(t, c, "session/close", SessionCancelParams{SessionID: created.SessionID})
			if !b.Active() {
				t.Fatal("lost detached timer")
			}
			if restart {
				b.Close()
				b = start()
			}
			defer b.Close()
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no detached turn")
			}
			waitFor(t, func() bool { return !b.Active() })
			saved, err := session.NewFileStore(cfg.Session.Dir).Load(t.Context(), session.SessionID(created.SessionID))
			if err != nil || len(saved.Messages) < 2 || model.calls.Load() != 1 {
				t.Fatalf("missing detached output: %v %+v", err, saved)
			}
		})
	}
}
func TestBackendEventPost(t *testing.T) {
	c := newACPHarness(t, nil)
	cfg := c.server.cfg
	model := &backendEventModel{}
	b, err := startEvents(t.Context(), t.TempDir(), func(context.Context, *trigger.Scheduler) error { return fmt.Errorf("unexpected detached turn") })
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	c.server.UseEventBackend(b)
	initializeV2Test(t, c, false)
	created := createV2TestSession(t, c, cfg.WorkDir)
	sess := c.server.getSession(created.SessionID)
	sess.application.Engine = engine.NewEngine(engine.Config{Model: model})
	p := PostEventParams{SessionID: created.SessionID, Cwd: t.TempDir(), Name: "test", Prompt: "check me"}
	if _, err := c.server.postEvent(t.Context(), p); err == nil {
		t.Fatal("wrong project accepted")
	}
	p.Cwd = cfg.WorkDir
	mustCall(t, c, MethodPostEvent, p)
	waitFor(t, func() bool { return model.calls.Load() == 1 })
	waitFor(t, func() bool { sess.mu.Lock(); defer sess.mu.Unlock(); return !sess.prompting })
}
