package acp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/trigger"
)

// Exercise the real ACP and App prompt paths without an upstream model.
type sessionEventModel struct{ calls atomic.Int32 }

func (m *sessionEventModel) Send(ctx context.Context, req engine.ModelRequest) (engine.ModelResponse, error) {
	event, ok := trigger.Current(ctx)
	if !ok {
		return engine.ModelResponse{}, fmt.Errorf("missing event")
	}
	switch m.calls.Add(1) {
	case 1:
		if event.Source != "user" {
			return engine.ModelResponse{}, fmt.Errorf("wrong starting event")
		}
		if _, err := trigger.Schedule(ctx, "custom", trigger.Spec{Name: "later", Prompt: "/help", Cron: "@once 30ms"}); err != nil {
			return engine.ModelResponse{}, err
		}
	case 2:
		if event.Source != "custom" || event.Name != "later" || !strings.Contains(req.Prompt, "/help") {
			return engine.ModelResponse{}, fmt.Errorf("unexpected scheduled prompt")
		}
		if err := trigger.Emit(ctx, "custom", "nested", "run"); err == nil {
			return engine.ModelResponse{}, fmt.Errorf("accepted nested event")
		}
	default:
		return engine.ModelResponse{}, fmt.Errorf("unexpected extra model call")
	}
	return engine.ModelResponse{Text: "ok"}, nil
}

type cancellationModel chan context.Context

func (m cancellationModel) Send(ctx context.Context, _ engine.ModelRequest) (engine.ModelResponse, error) {
	m <- ctx
	<-ctx.Done()
	return engine.ModelResponse{}, ctx.Err()
}
func TestACPV2SessionEventsCancelCause(t *testing.T) {
	for _, method := range []string{MethodSessionCancel, "session/close"} {
		t.Run(method, func(t *testing.T) {
			client := newACPHarness(t, nil)
			initializeV2Test(t, client, false)
			created := createV2TestSession(t, client, t.TempDir())
			sess := client.server.getSession(created.SessionID)
			model := make(cancellationModel, 1)
			sess.application.Engine = engine.NewEngine(engine.Config{Model: model})
			v2TestPrompt(t, client, map[string]any{"sessionId": created.SessionID, "prompt": []ContentBlock{{Type: "text", Text: "start"}}})
			var ctx context.Context
			select {
			case ctx = <-model:
			case <-time.After(5 * time.Second):
				t.Fatal("model never started")
			}
			mustCall(t, client, method, SessionCancelParams{SessionID: created.SessionID})
			if ctx.Err() != context.Canceled || errors.Is(context.Cause(ctx), trigger.ErrUserCancel) != (method == MethodSessionCancel) {
				t.Fatalf("%s: %v", method, context.Cause(ctx))
			}
		})
	}
}

func TestACPV2SessionEventsWakeIdleOnce(t *testing.T) {
	client := newACPHarness(t, nil)
	initializeV2Test(t, client, false)
	created := createV2TestSession(t, client, t.TempDir())
	sess := client.server.getSession(created.SessionID)
	model := &sessionEventModel{}
	sess.application.Engine = engine.NewEngine(engine.Config{Model: model})
	v2TestPrompt(t, client, map[string]any{"sessionId": created.SessionID, "prompt": []ContentBlock{{Type: "text", Text: "start"}}})
	waitFor(t, func() bool {
		completed := 0
		for _, u := range client.v2Snapshot() {
			if u.SessionID == created.SessionID && u.Update.State == "idle" && u.Update.StopReason != "" {
				if u.Update.Error != nil {
					t.Fatal(u.Update.Error)
				}
				completed++
			}
		}
		return completed >= 2
	})
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if model.calls.Load() != 2 || len(sess.v2Prompts) != 2 || !strings.HasPrefix(sess.v2Prompts[1].MessageID, "custom-event-") || sess.v2Prompts[1].Fingerprint == "" {
		t.Fatalf("calls=%d prompts=%+v", model.calls.Load(), sess.v2Prompts)
	}
}
