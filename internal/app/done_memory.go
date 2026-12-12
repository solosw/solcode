package app

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	gomemory "github.com/solosw/gomemory"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/hook"
	memorymodel "github.com/solosw/solcode/internal/memory"
	"github.com/solosw/solcode/internal/session"
)

// One recent activity record per working partition keeps block-level events
// out of shared project knowledge and avoids growing the recall index per tool.
type doneActivity struct {
	Text     string   `json:"TextDone,omitempty"`
	Thinking bool     `json:"ThinkingDone,omitempty"`
	Tools    []string `json:"ToolDone,omitempty"`
}

func (a *App) withDoneMemory(ctx context.Context, current *session.Session) context.Context {
	if a == nil || a.memory == nil || !a.Config.Memory.Enabled || current == nil {
		return ctx
	}
	id, dir := string(current.Metadata.ID), current.Metadata.WorkDir
	if id == "" || !session.SameWorkDir(dir, a.Config.WorkDir) {
		return ctx
	}
	m := a.memory
	scope := m.scope(dir, id, workingLayer)
	var activity doneActivity
	dirty := false
	// The engine serializes block boundaries, including background completions.
	// Publish the first of each kind immediately, then coalesce changes until exit.
	return engine.WithDoneMemory(ctx, id, dir, func(b engine.DoneBlock) {
		first := false
		switch b.Name {
		case hook.EventThinkingDone:
			if activity.Thinking {
				return
			}
			activity.Thinking = true
			first = true
		case hook.EventTextDone:
			text := strings.Join(strings.Fields(strings.ToValidUTF8(b.Text, "")), " ")
			if text == "" || memorymodel.LooksSensitive(text) {
				return
			}
			text = truncateMemoryText(text, 240)
			if text == activity.Text {
				return
			}
			first = activity.Text == ""
			activity.Text = text
		case hook.EventToolDone:
			if len(b.Tool) > 96 || strings.TrimSpace(b.Tool) == "" || memorymodel.LooksSensitive(b.Tool) {
				return
			}
			status := b.Tool + " ok"
			if b.Failed {
				status = b.Tool + " failed"
			}
			if slices.Contains(activity.Tools, status) {
				return
			}
			first = len(activity.Tools) == 0
			if len(activity.Tools) == 8 {
				activity.Tools = slices.Delete(activity.Tools, 0, 1)
			}
			activity.Tools = append(activity.Tools, status)
		case hook.EventDone:
			if !dirty {
				return
			}
		default:
			return
		}
		dirty = true
		if !first && b.Name != hook.EventDone {
			return
		}
		if err := m.saveDoneActivity(ctx, scope, activity); err != nil {
			if ctx.Err() == nil {
				jevLog("working activity not stored: " + err.Error())
			}
			return
		}
		dirty = false
	})
}

func (m *memoryRuntime) saveDoneActivity(ctx context.Context, scope gomemory.Scope, activity doneActivity) error {
	ref := gomemory.MemoryRef{Partition: gomemory.Partition{Scope: scope, Layer: workingLayer}, ID: "last_activity"}
	payload, _ := json.Marshal(activity)
	var parts []string
	if activity.Text != "" {
		parts = append(parts, fmt.Sprintf("Assistant update (%d chars)", len([]rune(activity.Text))))
	}
	if len(activity.Tools) > 0 {
		parts = append(parts, activity.Tools[max(0, len(activity.Tools)-3):]...)
	}
	if len(parts) == 0 {
		parts = append(parts, "ThinkingDone")
	}
	summary, _ := json.Marshal(strings.TrimSpace(truncateMemoryText(strings.Join(parts, ", "), 80)))
	expiry := time.Now().Add(24 * time.Hour)
	draft := gomemory.Draft{Kind: gomemory.KindEvent, Content: string(payload), Attributes: map[string]json.RawMessage{"summary": summary}, ExpiresAt: &expiry, Sources: []gomemory.SourceRef{{ID: scope.OwnerID, Role: "session"}}}
	change := gomemory.Change{Ref: ref, Kind: gomemory.ChangeCreate, Draft: &draft}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	existing, err := m.store.Get(ctx, ref)
	if err == nil {
		if existing.VisibleAt(time.Now()) && existing.Content == draft.Content {
			return nil
		}
		change.Kind = gomemory.ChangeReplace
		change.ExpectedVersion = existing.Version
	} else if !errors.Is(err, gomemory.ErrNotFound) {
		return err
	}
	_, err = m.store.Commit(ctx, gomemory.ChangeSet{OperationID: "done:" + rand.Text(), Partition: ref.Partition, Changes: []gomemory.Change{change}})
	return err
}
