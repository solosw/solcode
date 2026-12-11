package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/solosw/solcode/internal/agent"
	"github.com/solosw/solcode/internal/app"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/tool"
)

func TestACPSwarmPromptScopeAndSkillCollision(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			project, skills, sessions := t.TempDir(), t.TempDir(), t.TempDir()
			writeACPSkill(t, skills, "swarm", "")
			type invocation struct {
				group  agent.SwarmContext
				swarm  bool
				prompt string
			}
			calls := make(chan invocation, 2)
			client := newACPHarnessWithConfig(t, func(cfg config.Config) config.Config {
				cfg.WorkDir, cfg.Session.Dir, cfg.Skills.Paths = project, sessions, []string{skills}
				return cfg
			}, func(ctx context.Context, _ *app.App, _, prompt, _ string, _ int, _ StreamEmitter) (agent.AgentResult, error) {
				group, ok := agent.SwarmFromContext(ctx)
				calls <- invocation{group, ok, prompt}
				return agent.AgentResult{Output: "finished"}, nil
			})
			var id string
			if version == 2 {
				initializeV2Test(t, client, true)
				created := createV2TestSession(t, client, project)
				id = created.SessionID
				commands := map[string]v2Command{}
				for _, command := range created.AvailableCommands {
					commands[command.Name] = command
				}
				if commands["swarm"].Type != "command" || commands["skill.swarm"].Type != "skill" {
					t.Fatalf("command collision: %+v", commands)
				}
			} else {
				mustCall(t, client, MethodInitialize, map[string]any{"protocolVersion": 1})
				var created SessionNewResult
				if err := json.Unmarshal(mustCall(t, client, MethodSessionNew, SessionNewParams{Cwd: project}), &created); err != nil {
					t.Fatal(err)
				}
				id = created.SessionID
			}
			sess := client.server.getSession(id)
			mode := sess.cfg.Permissions.Mode
			if _, ok := sess.skillCommands()["skill.swarm"]; !ok {
				t.Fatal("builtin hid colliding skill")
			}
			for _, input := range []string{"/swarm Investigate the parser", "Continue normally"} {
				mustCall(t, client, MethodSessionPrompt, SessionPromptParams{SessionID: id, Prompt: []ContentBlock{{Type: "text", Text: input}}})
				var got invocation
				select {
				case got = <-calls:
				case <-time.After(5 * time.Second):
					t.Fatal("prompt did not reach normal agent loop")
				}
				if strings.HasPrefix(input, "/swarm") {
					if !got.swarm || got.group.WorkspaceMode != agent.WorkspaceEmpty || got.group.ProjectDir != project || !strings.Contains(got.prompt, "Investigate the parser") {
						t.Fatalf("swarm invocation: %+v", got)
					}
				} else if got.swarm || got.prompt != input {
					t.Fatalf("ordinary prompt inherited group: %+v", got)
				}
				waitFor(t, func() bool { sess.mu.Lock(); defer sess.mu.Unlock(); return !sess.prompting })
				sess.mu.Lock()
				after := sess.cfg.Permissions.Mode
				sess.mu.Unlock()
				if after != mode {
					t.Fatalf("swarm changed mode from %s to %s", mode, after)
				}
			}
		})
	}
}

func TestACPSwarmSubagentUsesExecutionWorkDirLiveAndReplay(t *testing.T) {
	project := t.TempDir()
	coordinator := agent.NewCoordinator(replayRunner{})
	coordinator.SetWorkspacePreparer(agent.NewLocalWorkspacePreparer(t.TempDir()))
	cfg := agent.AgentConfig{ID: "workspace-child", RunID: "workspace-run", ParentID: "main", ParentSessionID: "root", ProjectDir: project, WorkDir: project, SwarmID: "swarm-test", WorkspaceMode: agent.WorkspaceEmpty, Prompt: "Inspect"}
	if _, err := coordinator.Spawn(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.Wait(t.Context(), cfg.ID); err != nil {
		t.Fatal(err)
	}
	record, err := coordinator.Get(t.Context(), cfg.ID, agent.Scope{WorkDir: project})
	if err != nil {
		t.Fatal(err)
	}
	if record.Status.WorkDir == project {
		t.Fatal("test worker did not get a private workspace")
	}
	server, root, _ := newSubagentRecorder()
	root.workDir, root.application = project, &app.App{Coordinator: coordinator}
	server.emitSubagentProgress(root, tool.AgentProgressEvent{AgentID: string(cfg.ID), RunID: cfg.RunID, Kind: "started"})
	if got := root.subagents[string(cfg.ID)].session.workDir; got != record.Status.WorkDir {
		t.Fatalf("live cwd=%s want=%s", got, record.Status.WorkDir)
	}
	root.subagents = nil
	if err := server.replayPersistedSubagents(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	restored := root.subagents[string(cfg.ID)]
	if restored == nil || restored.session.workDir != record.Status.WorkDir {
		t.Fatalf("replayed workspace: %+v", restored)
	}
}
