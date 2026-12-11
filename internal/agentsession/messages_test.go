package agentsession_test

import (
	"context"
	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/agentsession"
	"testing"
	"time"
)

type mailboxRunner struct {
	run func(context.Context, agent.SessionRequest) agent.AgentResult
}

func (r mailboxRunner) Run(ctx context.Context, cfg agent.AgentConfig) agent.AgentResult {
	return r.run(ctx, agent.SessionRequest{Config: cfg})
}
func (r mailboxRunner) RunSession(ctx context.Context, req agent.SessionRequest) agent.AgentResult {
	return r.run(ctx, req)
}

func TestDirectMailboxSurvivesRestartAndResumesSavedConversation(t *testing.T) {
	dir, project := t.TempDir(), t.TempDir()
	cfg := agent.AgentConfig{ID: "child", RunID: "initial-run", ParentID: "main", ParentSessionID: "main-session", Role: agent.AgentRoleTask, WorkDir: project, Prompt: "original", ForkContext: "none"}
	parent := agent.MessageScope{Scope: agent.Scope{ParentID: cfg.ParentID, ParentSessionID: cfg.ParentSessionID, WorkDir: project}, Main: true}
	store := agentsession.NewFileStore(dir)
	c := agent.NewCoordinator(mailboxRunner{run: func(ctx context.Context, req agent.SessionRequest) agent.AgentResult {
		if err := req.Save(agent.Checkpoint{Snapshot: agent.Snapshot{Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("persisted conversation")), sdk.NewAssistantMessage(sdk.NewTextBlock("old answer"))}}, Stage: "response"}); err != nil {
			return agent.AgentResult{Error: err.Error()}
		}
		return agent.AgentResult{Output: "done"}
	}}, store)
	if _, err := c.Spawn(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if result, err := c.WaitRun(t.Context(), cfg.ID, cfg.RunID); err != nil || result.Error != "" {
		t.Fatalf("initial=%+v %v", result, err)
	}
	req := agent.SendMessageRequest{AgentID: cfg.ID, MessageID: "persistent-message", Message: "continue the API"}
	original, err := c.SendMessage(t.Context(), parent, req)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	var resumed *agent.Coordinator
	got := make(chan agent.AgentConfig, 1)
	resumed = agent.NewCoordinator(mailboxRunner{run: func(ctx context.Context, req agent.SessionRequest) agent.AgentResult {
		if len(req.Snapshot.Messages) != 2 {
			t.Errorf("saved conversation lost: %+v", req.Snapshot)
		}
		pending, err := resumed.PendingMessages(ctx, req.Config.ID, req.Config.RunID)
		if err != nil || len(pending) != 1 {
			return agent.AgentResult{Error: "missing persisted inbox"}
		}
		messages := append(req.Snapshot.Messages, sdk.NewUserMessage(sdk.NewTextBlock(pending[0].ContextText())))
		if err := req.Save(agent.Checkpoint{Snapshot: agent.Snapshot{Messages: messages}, Stage: "agent_messages"}); err != nil {
			return agent.AgentResult{Error: err.Error()}
		}
		if err := resumed.AckMessages(ctx, req.Config.ID, req.Config.RunID, []string{pending[0].ID}); err != nil {
			return agent.AgentResult{Error: err.Error()}
		}
		got <- req.Config
		return agent.AgentResult{Output: "received"}
	}}, agentsession.NewFileStore(dir))
	defer resumed.Close()
	duplicate, err := resumed.SendMessage(t.Context(), parent, req)
	if err != nil || !duplicate.CreatedAt.Equal(original.CreatedAt) {
		t.Fatalf("restart idempotence=%+v %v", duplicate, err)
	}
	resumed.SetMessageResumer(func(_ context.Context, cfg agent.AgentConfig) (agent.AgentConfig, error) { return cfg, nil })
	select {
	case active := <-got:
		if result, err := resumed.WaitRun(t.Context(), active.ID, active.RunID); err != nil || result.Error != "" {
			t.Fatalf("resume=%+v %v", result, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("persisted idle inbox did not wake")
	}
	history, err := resumed.MessageHistory(t.Context(), parent, cfg.ID)
	if err != nil || len(history) != 1 || history[0].DeliveredAt == nil || history[0].DeliveredRunID == cfg.RunID {
		t.Fatalf("durable receipt=%+v %v", history, err)
	}
	reopened := agentsession.NewFileStore(dir)
	messages, err := reopened.LoadMessages(t.Context())
	if err != nil || len(messages) != 1 || messages[0].DeliveredAt == nil {
		t.Fatalf("receipt lost on disk: %+v %v", messages, err)
	}
}

func TestParentMailboxReplayAndReceiptSurviveRestart(t *testing.T) {
	dir, project := t.TempDir(), t.TempDir()
	store := agentsession.NewFileStore(dir)
	message := agent.Message{ID: "parent-message", SenderID: "child", SenderRunID: "old-run", RecipientID: "main", RecipientMain: true, RecipientSessionID: "owner", ProjectDir: project, RootID: "main", RootSessionID: "owner", Text: "durable notification", CreatedAt: time.Now()}
	if err := store.SaveMessage(t.Context(), message); err != nil {
		t.Fatal(err)
	}
	c := agent.NewCoordinator(nil, agentsession.NewFileStore(dir))
	defer c.Close()
	wakes := 0
	c.SetMessageHandler(func(m agent.Message) {
		wakes++
		if m.ID != message.ID || !m.RecipientMain {
			t.Errorf("wrong replay: %+v", m)
		}
	})
	scope := agent.Scope{ParentID: "main", ParentSessionID: "owner", WorkDir: project}
	pending, err := c.ParentMessages(t.Context(), scope)
	if err != nil || len(pending) != 1 || wakes != 1 {
		t.Fatalf("replay=%+v wakes=%d err=%v", pending, wakes, err)
	}
	if err := c.AckParentMessages(t.Context(), scope, []string{message.ID}); err != nil {
		t.Fatal(err)
	}
	reopened := agent.NewCoordinator(nil, agentsession.NewFileStore(dir))
	defer reopened.Close()
	reopened.SetMessageHandler(func(agent.Message) { t.Error("delivered parent message replayed") })
	if pending, err := reopened.ParentMessages(t.Context(), scope); err != nil || len(pending) != 0 {
		t.Fatalf("receipt lost: %+v %v", pending, err)
	}
}

func TestMailboxMetadataRetainsWorkspaceAndParentOwnership(t *testing.T) {
	store := agentsession.NewFileStore(t.TempDir())
	project, workspace := t.TempDir(), t.TempDir()
	cfg := agent.AgentConfig{ID: "private-child", RunID: "run", ParentID: "main", ParentSessionID: "owner", WorkDir: workspace, ProjectDir: project, SwarmID: "swarm-one", WorkspaceMode: agent.WorkspaceEmpty}
	status := agent.AgentStatus{ID: cfg.ID, RunID: cfg.RunID, ParentID: cfg.ParentID, ParentSessionID: cfg.ParentSessionID, WorkDir: workspace, ProjectDir: project, SwarmID: cfg.SwarmID, WorkspaceMode: cfg.WorkspaceMode, State: agent.AgentWaitingParent}
	record := &agent.Record{Config: cfg, Status: status, ParentRequests: []agent.ParentRequest{{ID: "question", AgentID: cfg.ID, RunID: cfg.RunID, Question: "confirm interface", CreatedAt: time.Now()}}}
	if err := store.Save(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	metadata, err := store.ListParentMailboxes(t.Context())
	if err != nil || len(metadata) != 1 {
		t.Fatalf("metadata=%+v %v", metadata, err)
	}
	got := metadata[0].Config
	if got.ID != cfg.ID || got.ParentID != cfg.ParentID || got.ParentSessionID != cfg.ParentSessionID || got.WorkDir != workspace || got.ProjectDir != project || got.SwarmID != cfg.SwarmID || got.WorkspaceMode != cfg.WorkspaceMode {
		t.Fatalf("workspace/ownership metadata lost: %+v", got)
	}
}
