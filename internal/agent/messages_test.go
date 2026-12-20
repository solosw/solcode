package agent

import (
	"context"
	"errors"
	sdk "github.com/anthropics/anthropic-sdk-go"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type messageRunner struct {
	run func(context.Context, SessionRequest) AgentResult
}

func (r messageRunner) Run(ctx context.Context, cfg AgentConfig) AgentResult {
	return r.run(ctx, SessionRequest{Config: cfg})
}
func (r messageRunner) RunSession(ctx context.Context, req SessionRequest) AgentResult {
	return r.run(ctx, req)
}

func messageTestCoordinator(t *testing.T) *Coordinator {
	t.Helper()
	c := NewCoordinator(messageRunner{run: func(ctx context.Context, _ SessionRequest) AgentResult {
		<-ctx.Done()
		return AgentResult{Error: ctx.Err().Error()}
	}})
	c.SetWorkspacePreparer(NewLocalWorkspacePreparer(t.TempDir()))
	t.Cleanup(c.Close)
	return c
}
func messageTestConfig(id, project string) AgentConfig {
	return AgentConfig{ID: AgentID(id), RunID: "run-" + id, ParentID: "main", ParentSessionID: "session", Role: AgentRoleTask, WorkDir: project, ForkContext: "none", Prompt: "original", AgentType: "worker"}
}
func spawnMessageAgent(t *testing.T, c *Coordinator, cfg AgentConfig) {
	t.Helper()
	if _, err := c.Spawn(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}
func messageChildScope(cfg AgentConfig) MessageScope {
	return MessageScope{Scope: Scope{ParentID: cfg.ID, ParentSessionID: string(cfg.ID), WorkDir: cfg.ProjectWorkDir()}, RunID: cfg.RunID, SwarmID: cfg.SwarmID}
}
func messageMainScope(project string) MessageScope {
	return MessageScope{Scope: Scope{ParentID: "main", ParentSessionID: "session", WorkDir: project}, Main: true}
}

func TestMessagesSiblingAuthorizationIdempotenceAndCancelledRuns(t *testing.T) {
	c := messageTestCoordinator(t)
	project := t.TempDir()
	a, b := messageTestConfig("a", project), messageTestConfig("b", project)
	foreign := messageTestConfig("foreign", project)
	foreign.ParentSessionID = "other-session"
	elsewhere := messageTestConfig("elsewhere", t.TempDir())
	for _, cfg := range []AgentConfig{a, b, foreign, elsewhere} {
		spawnMessageAgent(t, c, cfg)
	}
	req := SendMessageRequest{AgentID: b.ID, RunID: b.RunID, MessageID: "once", Message: "use interface v2"}
	first, err := c.SendMessage(t.Context(), messageChildScope(a), req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.SendMessage(t.Context(), messageChildScope(a), req)
	if err != nil || !second.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("duplicate=%+v %v", second, err)
	}
	pending, err := c.PendingMessages(t.Context(), b.ID, b.RunID)
	if err != nil || len(pending) != 1 || pending[0].SenderID != a.ID || pending[0].SenderRunID != a.RunID {
		t.Fatalf("inbox=%+v %v", pending, err)
	}
	req.Message = "conflicting retry"
	if _, err := c.SendMessage(t.Context(), messageChildScope(a), req); err == nil {
		t.Fatal("conflicting id accepted")
	}
	for _, target := range []AgentID{foreign.ID, elsewhere.ID} {
		if _, err := c.SendMessage(t.Context(), messageChildScope(a), SendMessageRequest{AgentID: target, Message: "forbidden"}); err == nil {
			t.Fatalf("foreign target %s accepted", target)
		}
	}
	spoof := messageChildScope(a)
	spoof.ParentID = b.ID
	if _, err := c.SendMessage(t.Context(), spoof, SendMessageRequest{AgentID: a.ID, Message: "spoof"}); err == nil {
		t.Fatal("forged sender accepted")
	}
	if err := c.AckMessages(t.Context(), a.ID, a.RunID, []string{first.ID}); err == nil {
		t.Fatal("foreign recipient ack accepted")
	}
	if _, err := c.PendingMessages(t.Context(), b.ID, "old-run"); err == nil {
		t.Fatal("stale recipient run accepted")
	}
	if err := c.AckMessages(t.Context(), b.ID, b.RunID, []string{first.ID}); err != nil {
		t.Fatal(err)
	}
	if err := c.AckMessages(t.Context(), b.ID, b.RunID, []string{first.ID}); err != nil {
		t.Fatal("receipt retry: ", err)
	}
	if pending, err = c.PendingMessages(t.Context(), b.ID, b.RunID); err != nil || len(pending) != 0 {
		t.Fatalf("delivered message remains pending: %+v %v", pending, err)
	}
	if err := c.CancelRun(b.ID, b.RunID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SendMessage(t.Context(), messageMainScope(project), SendMessageRequest{AgentID: b.ID, RunID: b.RunID, Message: "late"}); err == nil {
		t.Fatal("cancelled target accepted")
	}
	if _, err := c.SendMessage(t.Context(), messageChildScope(b), SendMessageRequest{AgentID: a.ID, Message: "late sender"}); err == nil {
		t.Fatal("cancelled sender accepted")
	}
}

func TestMessageIsolationIndependentOfWorkspace(t *testing.T) {
	c := messageTestCoordinator(t)
	project := t.TempDir()
	shared := messageTestConfig("shared", project)
	shared.SwarmID, shared.WorkspaceMode = "group", WorkspaceShared
	private := messageTestConfig("private", project)
	private.SwarmID, private.WorkspaceMode = "group", WorkspaceEmpty
	other := messageTestConfig("other", project)
	other.SwarmID, other.WorkspaceMode = "other", WorkspaceShared
	standalone := messageTestConfig("standalone", project)
	standalone.WorkspaceMode = WorkspaceEmpty
	for _, cfg := range []AgentConfig{shared, private, other, standalone} {
		spawnMessageAgent(t, c, cfg)
	}
	scope := messageChildScope(shared)
	if _, err := c.SendMessage(t.Context(), scope, SendMessageRequest{AgentID: private.ID, Message: "same group"}); err != nil {
		t.Fatal(err)
	}
	if history, err := c.MessageHistory(t.Context(), scope, private.ID); err != nil || len(history) != 1 {
		t.Fatalf("same-group history=%v err=%v", history, err)
	}
	for _, recipient := range []AgentConfig{other, standalone} {
		scope.SwarmID = recipient.SwarmID // Forged caller metadata must not change sender identity.
		if _, err := c.SendMessage(t.Context(), scope, SendMessageRequest{AgentID: recipient.ID, Message: "cross group"}); err == nil {
			t.Fatalf("cross-group message accepted for %s", recipient.ID)
		}
		if _, err := c.MessageHistory(t.Context(), scope, recipient.ID); err == nil {
			t.Fatalf("cross-group history allowed for %s", recipient.ID)
		}
	}
}

func TestMessagesSwarmIsolationAndInheritedCreationRoot(t *testing.T) {
	c := messageTestCoordinator(t)
	project := t.TempDir()
	a, b := messageTestConfig("a", project), messageTestConfig("b", project)
	a.SwarmID = "group-one"
	b.SwarmID = "group-two"
	a.WorkspaceMode = WorkspaceEmpty
	b.WorkspaceMode = WorkspaceEmpty
	spawnMessageAgent(t, c, a)
	spawnMessageAgent(t, c, b)
	if _, err := c.SendMessage(t.Context(), messageChildScope(a), SendMessageRequest{AgentID: b.ID, Message: "cross swarm"}); err == nil {
		t.Fatal("cross-swarm message accepted")
	}
	child := messageTestConfig("nested", project)
	child.ParentID = a.ID
	child.ParentSessionID = string(a.ID)
	spawnMessageAgent(t, c, child)
	// Workspace inheritance also assigns the host-controlled swarm id.
	nestedScope := messageChildScope(child)
	if _, err := c.SendMessage(t.Context(), nestedScope, SendMessageRequest{AgentID: a.ID, Message: "same group"}); err != nil {
		t.Fatal(err)
	}
	ordinary := messageTestConfig("ordinary", project)
	spawnMessageAgent(t, c, ordinary)
	nested := messageTestConfig("ordinary-nested", project)
	nested.ParentID = ordinary.ID
	nested.ParentSessionID = string(ordinary.ID)
	spawnMessageAgent(t, c, nested)
	sibling := messageTestConfig("ordinary-sibling", project)
	spawnMessageAgent(t, c, sibling)
	if _, err := c.SendMessage(t.Context(), messageChildScope(nested), SendMessageRequest{AgentID: sibling.ID, Message: "same creation root"}); err != nil {
		t.Fatal(err)
	}
}

func TestMessagesParentMailboxUsesExactSessionAndSingleWake(t *testing.T) {
	c := messageTestCoordinator(t)
	project := t.TempDir()
	a := messageTestConfig("a", project)
	spawnMessageAgent(t, c, a)
	var wakes atomic.Int32
	c.SetMessageHandler(func(m Message) {
		if !m.RecipientMain || m.RecipientID != "main" || m.RecipientSessionID != "session" {
			t.Errorf("wrong parent wake: %+v", m)
		}
		wakes.Add(1)
	})
	req := SendMessageRequest{AgentID: "parent", MessageID: "parent-once", Message: "interface ready"}
	m, err := c.SendMessage(t.Context(), messageChildScope(a), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.SendMessage(t.Context(), messageChildScope(a), req); err != nil {
		t.Fatal(err)
	}
	scope := messageMainScope(project).Scope
	wrong := scope
	wrong.ParentSessionID = "other"
	if msgs, err := c.ParentMessages(t.Context(), wrong); err != nil || len(msgs) != 0 {
		t.Fatalf("foreign parent read: %+v %v", msgs, err)
	}
	if err := c.AckParentMessages(t.Context(), wrong, []string{m.ID}); err == nil {
		t.Fatal("foreign parent ack accepted")
	}
	if msgs, err := c.ParentMessages(t.Context(), scope); err != nil || len(msgs) != 1 {
		t.Fatalf("parent inbox=%+v %v", msgs, err)
	}
	if wakes.Load() != 1 {
		t.Fatalf("wakes=%d", wakes.Load())
	}
	if err := c.AckParentMessages(t.Context(), scope, []string{m.ID}); err != nil {
		t.Fatal(err)
	}
	if msgs, err := c.ParentMessages(t.Context(), scope); err != nil || len(msgs) != 0 {
		t.Fatalf("parent receipt not retained: %+v %v", msgs, err)
	}
}

func TestMessagesIdleResumePreservesConversationIdentityAndCeiling(t *testing.T) {
	for _, mode := range []WorkspaceMode{WorkspaceShared, WorkspaceEmpty} {
		t.Run(string(mode), func(t *testing.T) { testIdleMessageResume(t, mode) })
	}
}

func testIdleMessageResume(t *testing.T, mode WorkspaceMode) {
	project := t.TempDir()
	cfg := messageTestConfig("idle-child", project)
	cfg.WorkspaceMode = mode
	cfg.AllowedTools = []string{"View"}
	var c *Coordinator
	var runs atomic.Int32
	resumed := make(chan AgentConfig, 1)
	c = NewCoordinator(messageRunner{run: func(ctx context.Context, req SessionRequest) AgentResult {
		if runs.Add(1) == 1 {
			messages := []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("original conversation")), sdk.NewAssistantMessage(sdk.NewTextBlock("saved answer"))}
			if err := req.Save(Checkpoint{Snapshot: Snapshot{Messages: messages}, Stage: "response"}); err != nil {
				return AgentResult{Error: err.Error()}
			}
			return AgentResult{Output: "done"}
		}
		if len(req.Snapshot.Messages) != 2 {
			t.Errorf("conversation lost: %+v", req.Snapshot)
		}
		pending, err := c.PendingMessages(ctx, req.Config.ID, req.Config.RunID)
		if err != nil || len(pending) != 1 {
			return AgentResult{Error: fmtMessageError(pending, err)}
		}
		messages := append(req.Snapshot.Messages, sdk.NewUserMessage(sdk.NewTextBlock(pending[0].ContextText())))
		if err := req.Save(Checkpoint{Snapshot: Snapshot{Messages: messages}, Stage: "agent_messages"}); err != nil {
			return AgentResult{Error: err.Error()}
		}
		if err := c.AckMessages(ctx, req.Config.ID, req.Config.RunID, []string{pending[0].ID}); err != nil {
			return AgentResult{Error: err.Error()}
		}
		resumed <- req.Config
		return AgentResult{Output: "received"}
	}})
	defer c.Close()
	c.SetWorkspacePreparer(NewLocalWorkspacePreparer(t.TempDir()))
	spawnMessageAgent(t, c, cfg)
	created := workspaceRecord(t, c, cfg.ID, project).Config
	if (created.WorkDir == project) != (mode == WorkspaceShared) {
		t.Fatalf("incorrect initial directory: %s", created.WorkDir)
	}
	if _, err := c.SendMessage(t.Context(), messageMainScope(project), SendMessageRequest{AgentID: cfg.ID, Message: "continue"}); err != nil {
		t.Fatal(err)
	}
	c.SetMessageResumer(func(_ context.Context, original AgentConfig) (AgentConfig, error) {
		original.ID = "forged"
		original.ParentID = "forged"
		original.ParentSessionID = "forged"
		original.WorkDir = "forged"
		original.ProjectDir = "forged"
		original.SwarmID = "forged"
		original.WorkspaceMode = WorkspaceWorktree
		original.AllowedTools = []string{"Write"}
		return original, nil
	})
	select {
	case got := <-resumed:
		if got.WorkDir != created.WorkDir || got.ProjectWorkDir() != project || got.SwarmID != "" || got.WorkspaceMode != mode {
			t.Fatalf("resume changed workspace or group: %+v", got)
		}
		if got.ID != cfg.ID || got.ParentID != cfg.ParentID || got.ParentSessionID != cfg.ParentSessionID || got.RunID == cfg.RunID || got.RunID == "" || !got.Detached || len(got.AllowedTools) != 1 || got.AllowedTools[0] != "__no_tools__" {
			t.Fatalf("resume escalated or reassigned identity: %+v", got)
		}
		if result, err := c.WaitRun(t.Context(), got.ID, got.RunID); err != nil || result.Error != "" {
			t.Fatalf("resume result=%+v %v", result, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("idle recipient was not resumed")
	}
	if runs.Load() != 2 {
		t.Fatalf("unexpected extra executions: %d", runs.Load())
	}
}

func fmtMessageError(messages []Message, err error) string {
	if err != nil {
		return err.Error()
	}
	return "expected one pending message"
}

func TestMessagesWakeFailureRetainsPendingEnvelope(t *testing.T) {
	project := t.TempDir()
	cfg := messageTestConfig("idle-child", project)
	c := NewCoordinator(messageRunner{run: func(context.Context, SessionRequest) AgentResult { return AgentResult{Output: "done"} }})
	defer c.Close()
	spawnMessageAgent(t, c, cfg)
	if _, err := c.WaitRun(t.Context(), cfg.ID, cfg.RunID); err != nil {
		t.Fatal(err)
	}
	failed := make(chan Message, 1)
	c.SetMessageHandler(func(m Message) {
		if m.WakeError != "" {
			failed <- m
		}
	})
	c.SetMessageResumer(func(context.Context, AgentConfig) (AgentConfig, error) {
		return AgentConfig{}, errors.New("permission was revoked")
	})
	if _, err := c.SendMessage(t.Context(), messageMainScope(project), SendMessageRequest{AgentID: cfg.ID, Message: "keep me"}); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-failed:
		if m.DeliveredAt != nil || !strings.Contains(m.WakeError, "revoked") {
			t.Fatalf("lost wake failure: %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("wake failure was not reported")
	}
	history, err := c.MessageHistory(t.Context(), messageMainScope(project), cfg.ID)
	if err != nil || len(history) != 1 || history[0].DeliveredAt != nil || history[0].WakeError == "" {
		t.Fatalf("lost pending message: %+v %v", history, err)
	}
}

func TestMessagesAcceptedBeforeCompletionWakeNextRun(t *testing.T) {
	project := t.TempDir()
	cfg := messageTestConfig("finishing", project)
	finish := make(chan struct{})
	received := make(chan struct{}, 1)
	var count atomic.Int32
	var c *Coordinator
	c = NewCoordinator(messageRunner{run: func(ctx context.Context, req SessionRequest) AgentResult {
		if count.Add(1) == 1 {
			select {
			case <-finish:
			case <-ctx.Done():
				return AgentResult{Error: ctx.Err().Error()}
			}
			return AgentResult{Output: "first finished"}
		}
		pending, err := c.PendingMessages(ctx, req.Config.ID, req.Config.RunID)
		if err != nil || len(pending) != 1 {
			return AgentResult{Error: "missing queued message after completion"}
		}
		if err := req.Save(Checkpoint{Snapshot: Snapshot{Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(pending[0].ContextText()))}}, Stage: "agent_messages"}); err != nil {
			return AgentResult{Error: err.Error()}
		}
		if err := c.AckMessages(ctx, req.Config.ID, req.Config.RunID, []string{pending[0].ID}); err != nil {
			return AgentResult{Error: err.Error()}
		}
		received <- struct{}{}
		return AgentResult{Output: "received"}
	}})
	defer c.Close()
	c.SetMessageResumer(func(_ context.Context, cfg AgentConfig) (AgentConfig, error) { return cfg, nil })
	spawnMessageAgent(t, c, cfg)
	if _, err := c.SendMessage(t.Context(), messageMainScope(project), SendMessageRequest{AgentID: cfg.ID, Message: "arrived before final boundary"}); err != nil {
		t.Fatal(err)
	}
	close(finish)
	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("message lost at run completion")
	}
	if count.Load() != 2 {
		t.Fatalf("unexpected polling runs: %d", count.Load())
	}
}

func TestMessagesUnchangedInboxDoesNotPollRunner(t *testing.T) {
	project := t.TempDir()
	cfg := messageTestConfig("idle", project)
	var calls atomic.Int32
	second := make(chan string, 1)
	c := NewCoordinator(messageRunner{run: func(_ context.Context, req SessionRequest) AgentResult {
		n := calls.Add(1)
		if n == 2 {
			second <- req.Config.RunID
		}
		if n > 2 {
			t.Errorf("unchanged inbox relaunched runner: %d", n)
		}
		return AgentResult{Output: "done without consuming inbox"}
	}})
	defer c.Close()
	spawnMessageAgent(t, c, cfg)
	if _, err := c.WaitRun(t.Context(), cfg.ID, cfg.RunID); err != nil {
		t.Fatal(err)
	}
	c.SetMessageResumer(func(_ context.Context, cfg AgentConfig) (AgentConfig, error) { return cfg, nil })
	if _, err := c.SendMessage(t.Context(), messageMainScope(project), SendMessageRequest{AgentID: cfg.ID, Message: "one continuation"}); err != nil {
		t.Fatal(err)
	}
	var runID string
	select {
	case runID = <-second:
	case <-time.After(3 * time.Second):
		t.Fatal("continuation did not run")
	}
	if _, err := c.WaitRun(t.Context(), cfg.ID, runID); err != nil {
		t.Fatal(err)
	}
	settled := make(chan struct{})
	go func() { c.messageWG.Wait(); close(settled) }()
	select {
	case <-settled:
	case <-time.After(3 * time.Second):
		t.Fatal("unchanged inbox caused a scheduling loop")
	}
	if calls.Load() != 2 {
		t.Fatalf("extra model polling executions: %d", calls.Load())
	}
}

func TestMessagesCoordinatorCloseCancelsPendingConfigurationRefresh(t *testing.T) {
	project := t.TempDir()
	cfg := messageTestConfig("idle", project)
	c := NewCoordinator(messageRunner{run: func(context.Context, SessionRequest) AgentResult { return AgentResult{Output: "done"} }})
	spawnMessageAgent(t, c, cfg)
	if _, err := c.WaitRun(t.Context(), cfg.ID, cfg.RunID); err != nil {
		t.Fatal(err)
	}
	refreshing := make(chan struct{})
	c.SetMessageResumer(func(ctx context.Context, _ AgentConfig) (AgentConfig, error) {
		close(refreshing)
		<-ctx.Done()
		return AgentConfig{}, ctx.Err()
	})
	if _, err := c.SendMessage(t.Context(), messageMainScope(project), SendMessageRequest{AgentID: cfg.ID, Message: "continue"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-refreshing:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh never started")
	}
	closed := make(chan struct{})
	go func() { c.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("close did not cancel config refresh")
	}
}
