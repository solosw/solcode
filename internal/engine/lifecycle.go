package engine

import (
	"context"
	"log"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	api "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/hook"
	"github.com/solosw/solcode/internal/trigger"
)

// Lifecycle observations are separate from the blocking pre/post execution hooks.
// Model callbacks and background completion drains run on the same engine loop.
type lifecycle struct {
	memory         func(DoneBlock)
	public         strings.Builder
	ctx            context.Context
	runtime        *hook.Runtime
	base           hook.Event
	open           hook.EventName
	tools          map[string]string
	text, thinking bool
}

func newLifecycle(ctx context.Context, r *hook.Runtime, req RunRequest) *lifecycle {
	cfg := req.AgentConfig
	event, _ := trigger.Current(ctx)
	l := &lifecycle{ctx: ctx, runtime: r, base: hook.Event{AgentID: string(cfg.ID), SessionID: nonEmpty(req.SessionID, string(cfg.ID)), RunID: cfg.RunID, MessageID: event.ID, Source: event.Source, WorkDir: cfg.WorkDir}, tools: make(map[string]string)}
	if !req.CompactOnly && (cfg.Role == "" || cfg.Role == agent.AgentRoleMain) {
		l.memory, _ = ctx.Value(doneMemoryKey{session: l.base.SessionID, dir: cfg.WorkDir}).(func(DoneBlock))
	}
	return l
}
func (l *lifecycle) emit(ev hook.Event) {
	if !l.runtime.Enabled(ev.Name) {
		return
	}
	ev.AgentID, ev.SessionID, ev.RunID, ev.MessageID, ev.Source, ev.WorkDir = l.base.AgentID, l.base.SessionID, l.base.RunID, l.base.MessageID, l.base.Source, l.base.WorkDir
	ctx := l.ctx
	if ctx.Err() != nil {
		ctx = trigger.WithScheduler(context.WithoutCancel(ctx), nil)
	}
	if _, err := l.runtime.Run(ctx, ev); err != nil {
		log.Printf("%s hook: %v", ev.Name, err)
	}
}
func (l *lifecycle) closeBlock() {
	if l.open != "" {
		if l.memory != nil {
			block := DoneBlock{Name: l.open}
			if l.open == hook.EventTextDone {
				block.Text = l.public.String()
				l.public.Reset()
			}
			l.memory(block)
		}
		l.emit(hook.Event{Name: l.open})
		l.open = ""
	}
}
func (l *lifecycle) beginBlock(thinking bool) hook.EventName {
	start, part, end := hook.EventTextStart, hook.EventTextDelta, hook.EventTextDone
	if thinking {
		start, part, end = hook.EventThinkingStart, hook.EventThinkingDelta, hook.EventThinkingDone
		l.thinking = true
	} else {
		l.text = true
	}
	if l.open != end {
		l.closeBlock()
		l.emit(hook.Event{Name: start})
		l.open = end
	}
	return part
}
func (l *lifecycle) delta(thinking bool, data string) {
	if data == "" {
		return
	}
	part := l.beginBlock(thinking)
	if !thinking && l.memory != nil && l.public.Len() < 1024 {
		l.public.WriteString(data[:min(len(data), 1024-l.public.Len())])
	}
	l.emit(hook.Event{Name: part, Delta: data})
}
func (l *lifecycle) toolDelta(id, name, data string) {
	l.closeBlock()
	if _, ok := l.tools[id]; !ok {
		l.tools[id] = name
		l.emit(hook.Event{Name: hook.EventToolStart, ToolUseID: id, ToolName: name})
	}
	if data != "" {
		l.emit(hook.Event{Name: hook.EventToolDelta, ToolUseID: id, ToolName: name, Delta: data})
	}
}
func (l *lifecycle) toolDone(name, output string, failed bool, id string) {
	if _, ok := l.tools[id]; !ok {
		return
	}
	delete(l.tools, id)
	if l.memory != nil {
		l.memory(DoneBlock{Name: hook.EventToolDone, Tool: name, Failed: failed})
	}
	l.emit(hook.Event{Name: hook.EventToolDone, ToolUseID: id, ToolName: name, ToolResult: output, IsError: failed})
}
func (l *lifecycle) bind(req *api.MessageRequest) {
	if !l.observeBlocks() {
		return
	}
	text, thinking := req.OnTextDelta, req.OnThinkingDelta
	req.OnTextDelta = func(data string) {
		l.delta(false, data)
		if text != nil {
			text(data)
		}
	}
	req.OnThinkingDelta = func(data string) {
		if l.runtime.Enabled(hook.EventThinkingDelta) {
			l.delta(true, data)
		} else {
			l.beginBlock(true)
		}
		if thinking != nil {
			thinking(data)
		}
	}
	req.OnToolInputDelta = l.toolDelta
}
func (l *lifecycle) observeBlocks() bool {
	if l.memory != nil {
		return true
	}
	for _, name := range []hook.EventName{hook.EventThinkingStart, hook.EventThinkingDelta, hook.EventThinkingDone, hook.EventTextStart, hook.EventTextDelta, hook.EventTextDone, hook.EventToolStart, hook.EventToolDelta, hook.EventToolDone} {
		if l.runtime.Enabled(name) {
			return true
		}
	}
	return false
}

func (l *lifecycle) response(msg *sdk.Message) {
	if !l.observeBlocks() {
		return
	}
	streamedText, streamedThinking := l.text, l.thinking
	if msg != nil {
		for _, b := range msg.Content {
			switch b.Type {
			case "text":
				if !streamedText {
					l.delta(false, b.Text)
					l.closeBlock()
				}
			case "thinking":
				if !streamedThinking {
					if l.runtime.Enabled(hook.EventThinkingDelta) {
						l.delta(true, b.Thinking)
					} else {
						l.beginBlock(true)
					}
					l.closeBlock()
				}
			case "tool_use":
				if _, ok := l.tools[b.ID]; !ok {
					var input string
					if l.runtime.Enabled(hook.EventToolDelta) {
						input = string(api.RawInput(b.Input))
					}
					l.toolDelta(b.ID, b.Name, input)
				}
			}
		}
	}
	l.closeBlock()
	l.text, l.thinking = false, false
}
func (l *lifecycle) finish(result RunResult, hostTerminal bool) {
	l.closeBlock()
	for id, name := range l.tools {
		l.toolDone(name, "tool did not complete", true, id)
	}
	if l.memory != nil {
		l.memory(DoneBlock{Name: hook.EventDone})
	}
	if !hostTerminal {
		l.runtime.Finish(l.ctx, l.base, result.AgentResult.Error)
	}
}
