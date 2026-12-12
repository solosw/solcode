package engine

import (
	"context"

	"github.com/solosw/solcode/internal/hook"
)

// DoneBlock carries only bounded public text or tool status. ThinkingDone
// has no payload. Done flushes the last changes at the end of an attempt.
type DoneBlock struct {
	Name       hook.EventName
	Text, Tool string
	Failed     bool
}

type doneMemoryKey struct{ session, dir string }

// WithDoneMemory restricts the observer to the owning main run, even when
// a nested agent inherits its parent's context.
func WithDoneMemory(ctx context.Context, sessionID, workDir string, record func(DoneBlock)) context.Context {
	return context.WithValue(ctx, doneMemoryKey{session: sessionID, dir: workDir}, record)
}
