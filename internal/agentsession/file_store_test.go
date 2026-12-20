package agentsession_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/agentsession"
	"github.com/solosw/solcode/internal/session"
)

type historyRunner struct{ snapshots []agent.Snapshot }

func (r *historyRunner) Run(context.Context, agent.AgentConfig) agent.AgentResult {
	panic("must use persistent runner")
}
func (r *historyRunner) RunSession(_ context.Context, req agent.SessionRequest) agent.AgentResult {
	r.snapshots = append(r.snapshots, req.Snapshot)
	messages := append(req.Snapshot.Messages, sdk.NewUserMessage(sdk.NewTextBlock(req.Config.Prompt)), sdk.NewAssistantMessage(sdk.NewTextBlock("done")))
	err := req.Save(agent.Checkpoint{Snapshot: agent.Snapshot{Messages: messages}, UsageKnown: true, Usage: agent.TokenUsage{InputTokens: 10, CacheReadInputTokens: 7}, Stage: "response"})
	if err != nil {
		return agent.AgentResult{Error: err.Error(), NoRetry: true}
	}
	return agent.AgentResult{Output: "done"}
}

func config() agent.AgentConfig {
	return agent.AgentConfig{ID: "persistent-child", ParentID: "main", ParentSessionID: "session-one", Role: agent.AgentRoleTask, WorkDir: "/project", Prompt: "first", AllowedTools: []string{"View"}}
}
func scope(cfg agent.AgentConfig) agent.Scope {
	return agent.Scope{ParentID: cfg.ParentID, ParentSessionID: cfg.ParentSessionID, WorkDir: cfg.WorkDir}
}
func wait(t *testing.T, c *agent.Coordinator, id agent.AgentID) agent.AgentResult {
	t.Helper()
	r, err := c.Wait(t.Context(), id)
	if err != nil || r.Error != "" {
		t.Fatalf("wait: %+v %v", r, err)
	}
	return r
}

func TestListParentMailboxesSkipsTranscriptsAndResetsBetweenFiles(t *testing.T) {
	dir := t.TempDir()
	store := agentsession.NewFileStore(dir)
	for i, id := range []agent.AgentID{"mailbox-a", "mailbox-b"} {
		cfg := config()
		cfg.ID = id
		status := agent.AgentStatus{ID: id, RunID: "run", ParentID: cfg.ParentID, ParentSessionID: cfg.ParentSessionID, WorkDir: cfg.WorkDir, State: agent.AgentWaitingParent}
		record := &agent.Record{Config: cfg, Status: status, Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(strings.Repeat("history ", 32768)))}, Archived: i == 0}
		if i == 0 {
			record.ParentRequests = []agent.ParentRequest{{ID: "request", AgentID: id, RunID: "run", Question: "which interface?"}}
		}
		if err := store.Save(t.Context(), record); err != nil {
			t.Fatal(err)
		}
		// Legacy records also embed their transcript inside subagent metadata.
		metadata, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(map[string]any{"subagent": json.RawMessage(metadata), "messages": record.Messages, "compression": map[string]any{"archive": record.Messages}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "subagents", string(id)+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	records, err := store.ListParentMailboxes(t.Context())
	if err != nil || len(records) != 2 {
		t.Fatalf("mailboxes=%d err=%v", len(records), err)
	}
	for i, record := range records {
		if len(record.Messages) != 0 || record.Compression != nil || len(record.Runs) != 0 {
			t.Fatal("mailbox loaded transcript or run history")
		}
		if record.Status.RunID != "run" || record.Status.ParentSessionID != "session-one" || record.Archived != (i == 0) {
			t.Fatalf("mailbox metadata lost or carried between files: %+v", record)
		}
	}
	if len(records[0].ParentRequests) != 1 || records[0].ParentRequests[0].Question != "which interface?" || len(records[1].ParentRequests) != 0 {
		t.Fatal("requests lost or carried between files")
	}
}

func BenchmarkListParentMailboxesIncreasingFileSizes(b *testing.B) {
	dir := b.TempDir()
	store := agentsession.NewFileStore(dir)
	if err := os.MkdirAll(filepath.Join(dir, "subagents"), 0o700); err != nil {
		b.Fatal(err)
	}
	for i := range 16 {
		cfg := config()
		cfg.ID = agent.AgentID(fmt.Sprintf("mailbox-%02d", i))
		data, err := json.Marshal(map[string]any{
			"subagent": &agent.Record{Config: cfg, Status: agent.AgentStatus{ID: cfg.ID}},
			"padding":  strings.Repeat("x", (1<<20)+i),
		})
		if err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "subagents", string(cfg.ID)+".json"), data, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		records, err := store.ListParentMailboxes(b.Context())
		if err != nil || len(records) != 16 {
			b.Fatalf("mailboxes=%d err=%v", len(records), err)
		}
	}
}

func TestPendingMailboxIndexRecovery(t *testing.T) {
	dir := t.TempDir()
	reader, writer := agentsession.NewFileStore(dir), agentsession.NewFileStore(dir)
	cfg := config()
	cfg.ID = "indexed"
	cfg.Prompt = "large private task"
	record := &agent.Record{Config: cfg, Status: agent.AgentStatus{ID: cfg.ID, RunID: "run", State: agent.AgentWaitingParent}, Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("large private transcript"))}}
	save := func() {
		t.Helper()
		if err := writer.Save(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	check := func(n int) {
		t.Helper()
		got, err := reader.ListPendingMailboxes(t.Context())
		if err != nil || len(got) != n || (n == 1 && got[0].ParentRequests[0].Question != "ready?") {
			t.Fatalf("pending=%+v err=%v", got, err)
		}
	}
	save()
	check(0)
	path := filepath.Join(dir, "subagents", "parent-index-v1", "indexed.json")
	stale, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(stale), "large private") {
		t.Fatalf("index includes transcript or unavailable: %v", err)
	}
	record.ParentRequests = []agent.ParentRequest{{ID: "req", RunID: "run", AgentID: cfg.ID, Question: "ready?"}}
	save()
	if err := os.WriteFile(path, stale, 0600); err != nil {
		t.Fatal(err)
	}
	check(1)
	reader = agentsession.NewFileStore(dir)
	check(1)
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check(1)
	if data, err := os.ReadFile(path); err != nil || !json.Valid(data) {
		t.Fatal("index was not rebuilt")
	}
	record.ParentRequests[0].AnsweredAt = &record.CreatedAt
	save()
	check(0)
	check(0)
}

func BenchmarkPendingMailboxes(b *testing.B) {
	store := agentsession.NewFileStore(b.TempDir())
	for i := range 16 {
		cfg := config()
		cfg.ID = agent.AgentID(fmt.Sprintf("mailbox-%02d", i))
		if err := store.Save(b.Context(), &agent.Record{Config: cfg, Status: agent.AgentStatus{ID: cfg.ID}, Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(strings.Repeat("x", 1<<20)))}}); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := store.ListPendingMailboxes(b.Context()); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if got, err := store.ListPendingMailboxes(b.Context()); err != nil || len(got) != 0 {
			b.Fatalf("pending=%v err=%v", got, err)
		}
	}
}

func TestListParentMailboxesRejectsInvalidMetadata(t *testing.T) {
	for _, data := range []string{
		`{"subagent":`,
		`{"subagent":{"Config":{"ID":"different"},"Status":{"agent_id":"mailbox"}}}`,
		`{"subagent":{"Config":{"ID":"mailbox"},"Status":{"agent_id":"different"}}}`,
		`{"subagent":null}`,
	} {
		t.Run(data, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "subagents")
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, "mailbox.json"), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := agentsession.NewFileStore(dir).ListParentMailboxes(t.Context()); err == nil {
				t.Fatal("invalid metadata accepted")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := agentsession.NewFileStore(t.TempDir()).ListParentMailboxes(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled scan: %v", err)
	}
}

func TestListParentMailboxesMatchesNarrowUnmarshal(t *testing.T) {
	dir := t.TempDir()
	store := agentsession.NewFileStore(dir)
	folder := filepath.Join(dir, "subagents")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tail := range []string{
		"",
		",\"subagent\":null",
		",\"Subagent\":{\"Config\":null,\"Status\":{\"parent_session_id\":\"other\"},\"parent_requests\":null,\"archived\":null}",
		",\"subagent\":{\"config\":{\"ID\":\"mailbox\"},\"archived\":false,\"parent_requests\":[]}",
	} {
		cfg := config()
		cfg.ID = "mailbox"
		record := agent.Record{Config: cfg, Status: agent.AgentStatus{ID: cfg.ID, RunID: "run", ParentID: cfg.ParentID, ParentSessionID: cfg.ParentSessionID, WorkDir: cfg.WorkDir}, Archived: true, ParentRequests: []agent.ParentRequest{{ID: "req", AgentID: cfg.ID, RunID: "run", Question: "question"}}, Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock(strings.Repeat("legacy text ", 65536)))}}
		meta, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		data := []byte("{\"messages\":[\"" + strings.Repeat("transcript", 65536) + "\"],\"subagent\":" + string(meta) + tail + "}")
		var want struct {
			Subagent struct {
				Config struct {
					ID              agent.AgentID
					ParentID        agent.AgentID
					ParentSessionID string
					WorkDir         string
					ProjectDir      string              `json:"project_dir"`
					SwarmID         string              `json:"swarm_id"`
					WorkspaceMode   agent.WorkspaceMode `json:"workspace_mode"`
				}
				Status         agent.AgentStatus
				ParentRequests []agent.ParentRequest `json:"parent_requests"`
				Archived       bool
			} `json:"subagent"`
		}
		if err := json.Unmarshal(data, &want); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "mailbox.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := store.ListParentMailboxes(t.Context())
		expected := &agent.Record{Config: agent.AgentConfig{ID: want.Subagent.Config.ID, ParentID: want.Subagent.Config.ParentID, ParentSessionID: want.Subagent.Config.ParentSessionID, WorkDir: want.Subagent.Config.WorkDir, ProjectDir: want.Subagent.Config.ProjectDir, SwarmID: want.Subagent.Config.SwarmID, WorkspaceMode: want.Subagent.Config.WorkspaceMode}, Status: want.Subagent.Status, ParentRequests: want.Subagent.ParentRequests, Archived: want.Subagent.Archived}
		if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], expected) {
			t.Fatalf("tail %q: got %+v, %v; want %+v", tail, got, err, expected)
		}
	}
}

func TestHistorySurvivesCoordinatorAndStoreRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := config()
	runner := &historyRunner{}
	first := agent.NewCoordinator(runner, agentsession.NewFileStore(dir))
	if _, err := first.Spawn(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	initial := wait(t, first, cfg.ID)
	secondRunner := &historyRunner{}
	second := agent.NewCoordinator(secondRunner, agentsession.NewFileStore(dir))
	before, err := second.Get(t.Context(), cfg.ID, scope(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Messages) != 2 || before.Result.Output != "done" || before.Status.State != agent.AgentIdle {
		t.Fatalf("record: %+v", before)
	}
	cfg.Prompt = "continue"
	cfg.ParentID = "another-main"
	cfg.ParentSessionID = "session-two"
	cfg.AllowedTools = nil
	if _, err := second.Resume(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	result := wait(t, second, cfg.ID)
	if result.AgentID != initial.AgentID || result.RunID == initial.RunID || result.RunID == "" {
		t.Fatalf("ids: %+v %+v", initial, result)
	}
	if len(secondRunner.snapshots) != 1 || len(secondRunner.snapshots[0].Messages) != 2 {
		t.Fatalf("missing restored history")
	}
	saved, err := second.Get(t.Context(), cfg.ID, scope(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Runs) != 2 || len(saved.Messages) != 4 || len(saved.Config.AllowedTools) != 1 || saved.Config.AllowedTools[0] != "View" {
		t.Fatalf("saved: %+v", saved)
	}
	if len(saved.MessageTimestamps) != 4 || !saved.MessageTimestamps[0].Equal(before.MessageTimestamps[0]) {
		t.Fatal("resuming reset historical message timestamps")
	}
	if saved.ForkParentSessionID != "session-one" || saved.Runs[0].ParentSessionID != "session-one" || saved.Runs[1].ParentSessionID != "session-two" || saved.Runs[1].ParentID != "another-main" {
		t.Fatalf("cross-session provenance lost: %+v", saved)
	}
	if saved.Runs[0].Usage.CacheReadInputTokens != 7 {
		t.Fatalf("usage not saved")
	}
	if _, err := second.Get(t.Context(), cfg.ID, agent.Scope{ParentID: "other"}); err == nil {
		t.Fatal("foreign scope allowed")
	}
	if _, err := second.Resume(t.Context(), agent.AgentConfig{ID: "missing"}); !errors.Is(err, agent.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if err := second.Archive(t.Context(), cfg.ID, scope(cfg)); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Resume(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "archived") {
		t.Fatalf("archive resume: %v", err)
	}
}

func TestExclusiveLockAndProcessExitRecovery(t *testing.T) {
	if dir := os.Getenv("SOLCODE_LOCK_CHILD_DIR"); dir != "" {
		_, err := agentsession.NewFileStore(dir).Acquire(context.Background(), "crash-child")
		if err != nil {
			os.Exit(3)
		}
		os.Exit(0) // Deliberately do not release: simulate abrupt process termination.
	}
	dir := t.TempDir()
	store := agentsession.NewFileStore(dir)
	release, err := store.Acquire(t.Context(), "locked-child")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agentsession.NewFileStore(dir).Acquire(t.Context(), "locked-child"); !errors.Is(err, agent.ErrBusy) {
		t.Fatalf("second owner: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestExclusiveLockAndProcessExitRecovery$")
	cmd.Env = append(os.Environ(), "SOLCODE_LOCK_CHILD_DIR="+dir)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v %s", err, data)
	}
	release, err = store.Acquire(t.Context(), "crash-child")
	if err != nil {
		t.Fatalf("lock survived process death: %v", err)
	}
	defer release()
}

func TestForkSnapshotsSharedAndChildStoresOnlyDelta(t *testing.T) {
	dir := t.TempDir()
	store := agentsession.NewFileStore(dir)
	parent := agent.Snapshot{Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("shared parent history"))}, WorkingSet: json.RawMessage(`{"Goal":"goal"}`)}
	cfg := config()
	cfg.ForkContext = "full"
	cfg.ParentContext = parent
	c := agent.NewCoordinator(&historyRunner{}, store)
	if _, err := c.Spawn(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	wait(t, c, cfg.ID)
	one, err := c.Get(t.Context(), cfg.ID, scope(cfg))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ID = "second-child"
	if _, err := c.Spawn(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	wait(t, c, cfg.ID)
	two, err := c.Get(t.Context(), cfg.ID, scope(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if one.ForkID == "" || one.ForkID != two.ForkID {
		t.Fatalf("fork not shared: %q %q", one.ForkID, two.ForkID)
	}
	if len(one.Messages) != 2 || len(two.Messages) != 2 {
		t.Fatal("inherited messages duplicated")
	}
	history, err := c.History(t.Context(), cfg.ID, scope(cfg))
	if err != nil || len(history.Messages) != 3 {
		t.Fatalf("history: %+v %v", history, err)
	}
	// Main sessions never list the independent child namespace.
	metas, err := session.NewFileStore(dir).List(t.Context())
	if err != nil || len(metas) != 0 {
		t.Fatalf("main list: %+v %v", metas, err)
	}
}

type slowCancelRunner struct {
	started chan struct{}
	stop    chan struct{}
}

func (r *slowCancelRunner) Run(context.Context, agent.AgentConfig) agent.AgentResult {
	close(r.started)
	<-r.stop
	return agent.AgentResult{Output: "stopped"}
}

func TestResumeStaysBusyUntilCancelledRunnerActuallyExits(t *testing.T) {
	dir := t.TempDir()
	runner := &slowCancelRunner{started: make(chan struct{}), stop: make(chan struct{})}
	cfg := config()
	c := agent.NewCoordinator(runner, agentsession.NewFileStore(dir))
	if _, err := c.Spawn(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if err := c.Cancel(cfg.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resume(t.Context(), cfg); !errors.Is(err, agent.ErrBusy) {
		t.Fatalf("cancel released live runner: %v", err)
	}
	other := agent.NewCoordinator(&historyRunner{}, agentsession.NewFileStore(dir))
	if _, err := other.Resume(t.Context(), cfg); !errors.Is(err, agent.ErrBusy) {
		t.Fatalf("other coordinator bypassed lock: %v", err)
	}
	close(runner.stop)
	result, err := c.Wait(t.Context(), cfg.ID)
	if err != nil || !result.NoRetry || result.Error == "" {
		t.Fatalf("cancel: %+v %v", result, err)
	}
	if _, err := other.Resume(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	wait(t, other, cfg.ID)
}

func TestOverlappingForkSnapshotsShareIndividualMessages(t *testing.T) {
	dir := t.TempDir()
	store := agentsession.NewFileStore(dir)
	first := agent.Snapshot{Messages: []sdk.MessageParam{sdk.NewUserMessage(sdk.NewTextBlock("shared one")), sdk.NewAssistantMessage(sdk.NewTextBlock("shared two"))}}
	firstID, err := store.SaveFork(t.Context(), first)
	if err != nil {
		t.Fatal(err)
	}
	second := first
	second.Messages = append(append([]sdk.MessageParam(nil), first.Messages...), sdk.NewUserMessage(sdk.NewTextBlock("new turn")))
	secondID, err := store.SaveFork(t.Context(), second)
	if err != nil {
		t.Fatal(err)
	}
	if firstID == secondID {
		t.Fatal("distinct snapshots have identical ids")
	}
	files, err := os.ReadDir(filepath.Join(dir, "subagents", "forks", "messages"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("expected 3 unique message objects, got %d", len(files))
	}
	loaded, err := agentsession.NewFileStore(dir).LoadFork(t.Context(), secondID)
	if err != nil || len(loaded.Messages) != 3 {
		t.Fatalf("snapshot: %+v %v", loaded, err)
	}
}

func TestCrashWithPendingToolsRefusesAutomaticResume(t *testing.T) {
	dir := t.TempDir()
	store := agentsession.NewFileStore(dir)
	cfg := config()
	use := sdk.NewAssistantMessage(sdk.NewToolUseBlock("tool-unknown", map[string]any{"command": "mutate"}, "Bash"))
	r := &agent.Record{Config: cfg, Status: agent.AgentStatus{ID: cfg.ID, RunID: "old-run", State: agent.AgentRunning}, Messages: []sdk.MessageParam{use}, Context: []int{0}, Runs: []agent.RunRecord{{ID: "old-run", State: agent.AgentRunning}}}
	if err := store.Save(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	runner := &historyRunner{}
	c := agent.NewCoordinator(runner, agentsession.NewFileStore(dir))
	if _, err := c.Resume(t.Context(), cfg); !errors.Is(err, agent.ErrUncertain) {
		t.Fatalf("resume: %v", err)
	}
	if len(runner.snapshots) != 0 {
		t.Fatal("uncertain tool call triggered a runner")
	}
	// Acknowledgement is explicit; it appends unknown results, never invokes tools.
	cfg.AcknowledgeInterruption = true
	if _, err := c.Resume(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	wait(t, c, cfg.ID)
	if len(agent.PendingToolIDs(runner.snapshots[0].Messages)) != 0 {
		t.Fatal("unbalanced recovered exchange")
	}
	saved, err := c.Get(t.Context(), cfg.ID, scope(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if saved.Runs[0].State != agent.AgentInterrupted {
		t.Fatal("interrupted attempt lost")
	}
}
