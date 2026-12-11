package app

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/solosw/solcode/internal/agent"
)

func TestPrepareSwarmPromptRequestScope(t *testing.T) {
	project := t.TempDir()
	ctx, prompt, err := PrepareSwarmPrompt(t.Context(), "/SWARM\tInvestigate and fix the bug", project)
	if err != nil {
		t.Fatal(err)
	}
	group, ok := agent.SwarmFromContext(ctx)
	if !ok || group.ProjectDir != project || group.WorkspaceMode != agent.WorkspaceEmpty {
		t.Fatalf("group=%+v present=%v", group, ok)
	}
	if !strings.Contains(prompt, "Investigate and fix the bug") || !strings.Contains(prompt, project) || !strings.Contains(prompt, "Task") {
		t.Fatalf("missing task, reference path or delegation instructions: %q", prompt)
	}
	next, same, err := PrepareSwarmPrompt(ctx, prompt, project)
	if err != nil || same != prompt {
		t.Fatalf("second preparation changed prompt: %q %v", same, err)
	}
	if got, _ := agent.SwarmFromContext(next); got != group {
		t.Fatalf("group replaced: %+v", got)
	}
	fresh, ordinary, err := PrepareSwarmPrompt(t.Context(), "Continue normally", project)
	if err != nil || ordinary != "Continue normally" {
		t.Fatalf("ordinary prompt: %q %v", ordinary, err)
	}
	if _, ok := agent.SwarmFromContext(fresh); ok {
		t.Fatal("swarm leaked into another request")
	}
	another, _, err := PrepareSwarmPrompt(t.Context(), "/swarm Another task", project)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := agent.SwarmFromContext(another); got.ID == group.ID {
		t.Fatal("separate requests reused a swarm ID")
	}
}

func TestPrepareSwarmPromptOrdinaryInputAndUsage(t *testing.T) {
	for _, input := range []string{"hello", "/", "//swarm task", "/swarmish task", "text /swarm task", "/skill.swarm task"} {
		ctx, prompt, err := PrepareSwarmPrompt(t.Context(), input, "/missing-project")
		if err != nil || prompt != input {
			t.Fatalf("%q: prompt=%q error=%v", input, prompt, err)
		}
		if _, ok := agent.SwarmFromContext(ctx); ok {
			t.Fatalf("%q became a swarm", input)
		}
	}
	for _, input := range []string{"/swarm", "/swarm  ", "/SWARM\n"} {
		if _, _, err := PrepareSwarmPrompt(t.Context(), input, t.TempDir()); err == nil || !strings.Contains(err.Error(), "usage:") {
			t.Fatalf("%q: %v", input, err)
		}
	}
	if _, _, err := PrepareSwarmPrompt(t.Context(), "/swarm task", "/missing-project"); err == nil {
		t.Fatal("invalid project accepted")
	}
}

func TestPrepareSwarmPromptGitWorkspace(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	project := t.TempDir()
	if output, err := exec.CommandContext(t.Context(), "git", "-C", project, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", output, err)
	}
	ctx, _, err := PrepareSwarmPrompt(context.Background(), "/swarm Build a feature", project)
	if err != nil {
		t.Fatal(err)
	}
	group, ok := agent.SwarmFromContext(ctx)
	if !ok || group.WorkspaceMode != agent.WorkspaceWorktree {
		t.Fatalf("group=%+v present=%v", group, ok)
	}
}
