package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/agentsession"
	cpanthropic "github.com/solosw/solcode/internal/anthropic"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/engine"
	"github.com/solosw/solcode/internal/hook"
	"github.com/solosw/solcode/internal/permission"
	"github.com/solosw/solcode/internal/session"
	"github.com/solosw/solcode/internal/tool"
	"github.com/solosw/solcode/internal/trigger"
)

type mailboxRunner func(context.Context, agent.AgentConfig) agent.AgentResult

func (f mailboxRunner) Run(ctx context.Context, cfg agent.AgentConfig) agent.AgentResult {
	return f(ctx, cfg)
}

type mailboxClient struct{ calls atomic.Int32 }

func (c *mailboxClient) Create(ctx context.Context, _ cpanthropic.MessageRequest) (*sdk.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.calls.Add(1)
	var message sdk.Message
	err := json.Unmarshal([]byte(`{"id":"reply","type":"message","role":"assistant","model":"test","stop_reason":"end_turn","content":[{"type":"text","text":"received"}],"usage":{"input_tokens":1,"output_tokens":1}}`), &message)
	return &message, err
}

func mailboxApp(t *testing.T) (*App, *mailboxClient, *agentsession.FileStore) {
	t.Helper()
	cfg := config.Default()
	cfg.WorkDir = t.TempDir()
	cfg.Session.Dir = t.TempDir()
	cfg.Memory.Enabled = false
	cfg.Checkpoint.Enabled = false
	store := agentsession.NewFileStore(cfg.Session.Dir)
	a := &App{Config: cfg, Sessions: session.NewManager(session.NewFileStore(cfg.Session.Dir), "main")}
	a.Coordinator = agent.NewCoordinator(mailboxRunner(func(context.Context, agent.AgentConfig) agent.AgentResult { return agent.AgentResult{} }), store)
	a.configureAgentMessaging()
	client := &mailboxClient{}
	ec := engine.Config{Client: client, ModelName: "test", MaxTurns: 1}
	a.configureAgentMessageEngine(&ec)
	a.Engine = engine.NewEngine(ec)
	t.Cleanup(a.closeSessionTriggers)
	return a, client, store
}

func enqueueMailbox(t *testing.T, store *agentsession.FileStore, id, sessionID, dir string) agent.Message {
	t.Helper()
	message := agent.Message{ID: id, SenderID: "child", RecipientID: agent.AgentID(sessionID), RecipientMain: true, RecipientSessionID: sessionID, ProjectDir: dir, Text: "Please review the result"}
	if err := store.SaveMessage(t.Context(), message); err != nil {
		t.Fatal(err)
	}
	return message
}

func TestAgentMessagesIdleCheckpointDedupAndReceipt(t *testing.T) {
	a, client, store := mailboxApp(t)
	message := enqueueMailbox(t, store, "message-one", "main", a.Config.WorkDir)
	detach, err := a.AttachSessionTriggers("main", a.Config.WorkDir, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	event, ok := a.NextSessionTrigger("main", a.Config.WorkDir)
	if !ok {
		t.Fatal("persisted mailbox was not found on attach")
	}
	// Simulate a crash after the user prompt checkpoint but before its receipt.
	saved := session.NewSession("main", a.Config.WorkDir, "test")
	saved.Append(sdk.NewUserMessage(sdk.NewTextBlock(message.ContextText())))
	if err := a.Sessions.Save(t.Context(), saved); err != nil {
		t.Fatal(err)
	}
	result, err := a.RunSessionTrigger(t.Context(), event, 1)
	if err != nil || result.Error != "" {
		t.Fatalf("result=%+v error=%v", result, err)
	}
	if client.calls.Load() != 1 {
		t.Fatalf("model calls=%d", client.calls.Load())
	}
	current, err := a.Sessions.Load(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, m := range current.Messages {
		for _, b := range m.Content {
			if b.OfText != nil && b.OfText.Text == message.ContextText() {
				count++
			}
		}
	}
	if count != 1 {
		t.Fatalf("mail envelope inserted %d times", count)
	}
	pending, err := a.Coordinator.ParentMessages(t.Context(), agent.Scope{ParentID: "main", ParentSessionID: "main", WorkDir: a.Config.WorkDir})
	if err != nil || len(pending) != 0 {
		t.Fatalf("receipt missing: %+v %v", pending, err)
	}
	if _, ok := a.NextSessionTrigger("main", a.Config.WorkDir); ok {
		t.Fatal("acknowledged message woke session again")
	}
}

type eventClient struct {
	mailboxClient
	inspect func(context.Context)
}

func (c *eventClient) Create(ctx context.Context, req cpanthropic.MessageRequest) (*sdk.Message, error) {
	c.inspect(ctx)
	return c.mailboxClient.Create(ctx, req)
}

func TestSessionEventsDoneHookWakesOnlyOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash command")
	}
	a, client, _ := mailboxApp(t)
	dir := a.Config.WorkDir
	a.Hooks = hook.NewRuntime(hook.Config{Events: map[hook.EventName][]hook.MatcherConfig{hook.EventDone: {{Hooks: []hook.CommandConfig{{Command: `echo '{"emit":{"prompt":"verify"}}'`}}}}}})
	detach, err := a.AttachSessionTriggers("main", dir, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	if _, err = a.RunPromptWithSession(t.Context(), "main", "start", dir, 1); err != nil {
		t.Fatal(err)
	}
	event, ok := a.NextSessionTrigger("main", dir)
	if !ok || event.Name != "Done" || event.Source != "hook" {
		t.Fatal(event)
	}
	if _, err = a.RunSessionTrigger(t.Context(), event, 1); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.NextSessionTrigger("main", dir); ok || client.calls.Load() != 2 {
		t.Fatal("hook loop or missing delivery")
	}
}

func TestSessionEventsRequireConcreteInputAndSerialize(t *testing.T) {
	a, _, _ := mailboxApp(t)
	dir := a.Config.WorkDir
	if err := os.WriteFile(filepath.Join(dir, "private.txt"), []byte("secret text"), 0600); err != nil {
		t.Fatal(err)
	}
	var wakes atomic.Int32
	detach, err := a.AttachSessionTriggers("main", dir, func() { wakes.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	var sources []string
	client := &eventClient{inspect: func(ctx context.Context) {
		event, ok := trigger.Current(ctx)
		if !ok || event.ID == "" || event.SessionID != "main" || event.WorkDir != dir {
			t.Fatalf("missing event: %+v", event)
		}
		sources = append(sources, event.Source)
		if event.Source == "user" {
			for _, source := range []string{"hook", "custom"} {
				if err := trigger.Emit(ctx, source, "ready", "/swarm inspect @private.txt now"); err != nil {
					t.Fatal(err)
				}
			}
			if _, ok := a.NextSessionTrigger("main", dir); ok {
				t.Fatal("automatic run overlapped active user run")
			}
		} else if err := trigger.Emit(ctx, "custom", "again", "recursive prompt"); err == nil {
			t.Fatal("recursive wake")
		}
	}}
	a.Engine = engine.NewEngine(engine.Config{Client: client, ModelName: "test", MaxTurns: 1})
	if _, ok := a.NextSessionTrigger("main", dir); ok {
		t.Fatal("empty attachment created an input")
	}
	if _, err := a.RunPromptWithSession(t.Context(), "main", "   ", dir, 1); err == nil || client.calls.Load() != 0 {
		t.Fatal("empty input started model")
	}
	if result, err := a.RunPromptWithSession(t.Context(), "main", "start", dir, 1); err != nil || result.Error != "" {
		t.Fatalf("%v %s", err, result.Error)
	}
	if wakes.Load() < 2 {
		t.Fatal("missing wake notification")
	}
	for _, source := range []string{"hook", "custom"} {
		event, ok := a.NextSessionTrigger("main", dir)
		if !ok || event.Source != source || event.Name != "ready" {
			t.Fatalf("wrong trigger: %+v", event)
		}
		if _, ok := a.NextSessionTrigger("main", dir); ok {
			t.Fatal("claimed twice")
		}
		altered := event
		altered.Prompt = "override"
		if _, err := a.RunSessionTrigger(t.Context(), altered, 1); err == nil {
			t.Fatal("accepted changed event")
		}
		result, err := a.RunSessionTrigger(t.Context(), event, 1)
		if err != nil || result.Error != "" {
			t.Fatalf("%v %s", err, result.Error)
		}
		if _, err := a.RunSessionTrigger(t.Context(), event, 1); err == nil {
			t.Fatal("replayed completed event")
		}
	}
	if _, ok := a.NextSessionTrigger("main", dir); ok || !slices.Equal(sources, []string{"user", "hook", "custom"}) {
		t.Fatalf("unexpected event loop: %v", sources)
	}
	current, err := a.Sessions.Load(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(current.Messages)
	if err != nil || strings.Contains(string(encoded), "secret text") || !strings.Contains(string(encoded), "@private.txt") {
		t.Fatalf("event data expanded: %s, %v", encoded, err)
	}
}

func TestSessionEventsBoundedScopedAndCancelled(t *testing.T) {
	a, _, _ := mailboxApp(t)
	dir := a.Config.WorkDir
	detach, err := a.AttachSessionTriggers("main", dir, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	other := t.TempDir()
	release, err := a.AttachSessionTriggers("main", other, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, unbind, err := a.bindSessionTriggers(t.Context(), "main", dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"  ", strings.Repeat("x", 16385)} {
		if trigger.Emit(ctx, "custom", "bad", p) == nil {
			t.Fatal("invalid prompt")
		}
	}
	if _, err := trigger.Schedule(ctx, "custom", trigger.Spec{Name: "pending", Prompt: "cancel me", Cron: "@once 3600000ms"}); err != nil {
		t.Fatal(err)
	}
	for i := range 64 {
		if err := trigger.Emit(ctx, "custom", fmt.Sprintf("test%d", i), "check"); err != nil {
			t.Fatal(err)
		}
	}
	if trigger.Emit(ctx, "hook", "full", "extra") == nil {
		t.Fatal("queue overflow accepted")
	}
	unbind()
	if _, ok := a.NextSessionTrigger("main", other); ok {
		t.Fatal("cross-project event leak")
	}
	first, ok := a.NextSessionTrigger("main", dir)
	if !ok {
		t.Fatal("missing event")
	}
	a.FailSessionTrigger(first, nil)
	retry, ok := a.NextSessionTrigger("main", dir)
	if !ok || retry != first {
		t.Fatal("busy claim lost event")
	}
	if err := a.CancelSessionTriggers("main", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunSessionTrigger(t.Context(), first, 1); err == nil {
		t.Fatal("cancelled claim ran")
	}
	resumed, end, err := a.bindSessionTriggers(t.Context(), "main", dir)
	if err != nil {
		t.Fatal(err)
	}
	if pending, err := trigger.List(resumed); err != nil || len(pending) != 0 {
		t.Fatalf("cancelled schedule remained active: %+v, %v", pending, err)
	}
	end()
	if _, ok := a.NextSessionTrigger("main", dir); ok {
		t.Fatal("cancel did not clear queue")
	}
	detach()
	if trigger.Emit(context.WithoutCancel(resumed), "hook", "stale", "test") == nil {
		t.Fatal("detached scheduler accepted event")
	}
}

type failingMailboxSessionStore struct {
	session.Store
	fail bool
}

func (s *failingMailboxSessionStore) Save(ctx context.Context, current *session.Session) error {
	if s.fail {
		return errors.New("checkpoint disk failure")
	}
	return s.Store.Save(ctx, current)
}

func TestAgentMessagesPersistenceFailureDoesNotAckOrSpin(t *testing.T) {
	originalDelay := mainAgentRetryDelay
	mainAgentRetryDelay = time.Millisecond
	t.Cleanup(func() { mainAgentRetryDelay = originalDelay })
	a, client, store := mailboxApp(t)
	backing := &failingMailboxSessionStore{Store: session.NewFileStore(a.Config.Session.Dir)}
	a.Sessions = session.NewManager(backing, "main")
	if err := a.Sessions.Save(t.Context(), session.NewSession("main", a.Config.WorkDir, "test")); err != nil {
		t.Fatal(err)
	}
	enqueueMailbox(t, store, "message-fail", "main", a.Config.WorkDir)
	detach, _ := a.AttachSessionTriggers("main", a.Config.WorkDir, func() {})
	defer detach()
	event, ok := a.NextSessionTrigger("main", a.Config.WorkDir)
	if !ok {
		t.Fatal("no wake")
	}
	backing.fail = true
	result, err := a.RunSessionTrigger(t.Context(), event, 1)
	if err == nil && result.Error == "" {
		t.Fatal("checkpoint failure ignored")
	}
	if client.calls.Load() != 0 {
		t.Fatal("model ran before checkpoint acceptance")
	}
	pending, err := a.Coordinator.ParentMessages(t.Context(), agent.Scope{ParentID: "main", ParentSessionID: "main", WorkDir: a.Config.WorkDir})
	if err != nil || len(pending) != 1 {
		t.Fatalf("message lost: %+v %v", pending, err)
	}
	if _, ok := a.NextSessionTrigger("main", a.Config.WorkDir); ok {
		t.Fatal("failed wake spins without a new request")
	}
	backing.fail = false
}

func TestAgentMessagesBusyCancelAndScope(t *testing.T) {
	a, _, store := mailboxApp(t)
	enqueueMailbox(t, store, "message-busy", "main", a.Config.WorkDir)
	detach, _ := a.AttachSessionTriggers("main", a.Config.WorkDir, func() {})
	defer detach()
	otherDetach, _ := a.AttachSessionTriggers("other", a.Config.WorkDir, func() {})
	defer otherDetach()
	ctx, unbind, err := a.bindSessionTriggers(t.Context(), "main", a.Config.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := a.NextSessionTrigger("main", a.Config.WorkDir); ok {
		t.Fatal("idle wake overlapped running main")
	}
	if _, ok := a.NextSessionTrigger("other", a.Config.WorkDir); ok {
		t.Fatal("cross-session message leak")
	}
	if err := a.CancelSessionTriggers("main", a.Config.WorkDir); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != context.Canceled || !errors.Is(context.Cause(ctx), trigger.ErrUserCancel) {
		t.Fatal("active main was not cancelled")
	}
	unbind()
	if _, ok := a.NextSessionTrigger("main", a.Config.WorkDir); ok {
		t.Fatal("cancelled session immediately restarted")
	}
	resumed, release, err := a.bindSessionTriggers(t.Context(), "main", a.Config.WorkDir)
	if err != nil || resumed.Err() != nil {
		t.Fatal(err)
	}
	release()
	if _, ok := a.NextSessionTrigger("main", a.Config.WorkDir); !ok {
		t.Fatal("pending mail lost after cancellation")
	}
}

func TestAgentMessagesDurableEnqueueNotifiesOnlyRecipient(t *testing.T) {
	a, _, _ := mailboxApp(t)
	mainWake, otherWake := 0, 0
	detach, _ := a.AttachSessionTriggers("main", a.Config.WorkDir, func() { mainWake++ })
	defer detach()
	otherDetach, _ := a.AttachSessionTriggers("other", a.Config.WorkDir, func() { otherWake++ })
	defer otherDetach()
	mainBefore, otherBefore := mainWake, otherWake
	// Replace the runner while retaining the real durable send/handler path.
	var coordinator *agent.Coordinator
	coordinator = agent.NewCoordinator(mailboxRunner(func(ctx context.Context, cfg agent.AgentConfig) agent.AgentResult {
		_, err := coordinator.SendMessage(ctx, agent.MessageScope{Scope: agent.Scope{ParentID: cfg.ID, ParentSessionID: string(cfg.ID), WorkDir: cfg.WorkDir}, RunID: cfg.RunID}, agent.SendMessageRequest{AgentID: "parent", MessageID: "message-notify", Message: "finished"})
		if err != nil {
			return agent.AgentResult{Error: err.Error()}
		}
		return agent.AgentResult{}
	}))
	a.Coordinator = coordinator
	a.configureAgentMessaging()
	if _, err := coordinator.Spawn(t.Context(), agent.AgentConfig{ID: "sender", RunID: "sender-run", ParentID: "main", ParentSessionID: "main", WorkDir: a.Config.WorkDir}); err != nil {
		t.Fatal(err)
	}
	result, err := coordinator.Wait(t.Context(), "sender")
	if err != nil || result.Error != "" {
		t.Fatalf("send: %+v %v", result, err)
	}
	if mainWake != mainBefore+1 || otherWake != otherBefore {
		t.Fatal(fmt.Sprintf("wrong wake routing: main=%d other=%d", mainWake, otherWake))
	}
}

func TestAgentMessagesResumeUsesCurrentRoleSettingsAndPermissions(t *testing.T) {
	a, _, _ := mailboxApp(t)
	a.Permissions = permission.NewService(permission.ModeUltra)
	a.Tools = tool.NewRegistry()
	a.Tools.Register(tool.NewTaskTool(a.Coordinator))
	a.Config.Model = "current-model"
	a.Config.FastModel = "current-fast"
	a.Config.Subagents.Model = "configured-child"
	if err := a.refreshSubagentWorkerSettings(); err != nil {
		t.Fatal(err)
	}
	roleDir := filepath.Join(a.Config.WorkDir, ".solcode", "roles")
	if err := os.MkdirAll(roleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roleDir, "worker.toml"), []byte(`instructions = "current instructions"
model = "fast"
allowed_tools = ["View", "Edit"]
`), 0600); err != nil {
		t.Fatal(err)
	}
	original := agent.AgentConfig{ID: "child", RunID: "old-run", ParentID: "main", ParentSessionID: "main", AgentType: "worker", WorkDir: t.TempDir(), ProjectDir: a.Config.WorkDir, SwarmID: "swarm-one", WorkspaceMode: agent.WorkspaceEmpty, Model: "stale-model", RoleInstructions: "stale instructions", AllowedTools: []string{"View", "Bash"}}
	refreshed, err := a.refreshMessageRecipient(t.Context(), original)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.Model != "current-fast" || refreshed.RoleInstructions != "current instructions" || !slices.Equal(refreshed.AllowedTools, []string{"View"}) {
		t.Fatalf("stale config or broader tool ceiling: %+v", refreshed)
	}
	if refreshed.ID != original.ID || refreshed.RunID != original.RunID || refreshed.ParentID != original.ParentID || refreshed.ParentSessionID != original.ParentSessionID || refreshed.WorkDir != original.WorkDir || refreshed.ProjectDir != original.ProjectDir || refreshed.SwarmID != original.SwarmID || refreshed.WorkspaceMode != original.WorkspaceMode {
		t.Fatal("refresh changed persisted identity or workspace")
	}
	a.Permissions.DenyTool("Task")
	if _, err := a.refreshMessageRecipient(t.Context(), original); err == nil {
		t.Fatal("explicit Task denial ignored")
	}
	a.Permissions.AllowTool("Task")
	a.Permissions.SetMode(permission.ModeBypass)
	if _, err := a.refreshMessageRecipient(t.Context(), original); err == nil {
		t.Fatal("bypass opt-in bypassed")
	}
	a.Permissions.SetBypassSubagents(true)
	if _, err := a.refreshMessageRecipient(t.Context(), original); err != nil {
		t.Fatal(err)
	}
	original.AgentType = "custom-role"
	if _, err := a.refreshMessageRecipient(t.Context(), original); err == nil {
		t.Fatal("custom role resumed in bypass")
	}
	a.Permissions.SetMode(permission.ModePlan)
	if _, err := a.refreshMessageRecipient(t.Context(), original); err == nil {
		t.Fatal("plan mode resumed child")
	}
}
