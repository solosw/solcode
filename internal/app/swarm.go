package app

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/solosw/solcode/internal/agent"
)

// PrepareSwarmPrompt scopes delegation to this request without changing permissions.
func PrepareSwarmPrompt(ctx context.Context, prompt, workDir string) (context.Context, string, error) {
	input := strings.TrimSpace(prompt)
	if !strings.HasPrefix(input, "/") || strings.HasPrefix(input, "//") {
		return ctx, prompt, nil
	}
	body := strings.TrimSpace(strings.TrimPrefix(input, "/"))
	name, task := body, ""
	if i := strings.IndexFunc(body, unicode.IsSpace); i >= 0 {
		name, task = body[:i], strings.TrimSpace(body[i:])
	}
	if !strings.EqualFold(name, "swarm") {
		return ctx, prompt, nil
	}
	if task == "" {
		return ctx, "", fmt.Errorf("usage: /swarm <task>")
	}
	group, ok := agent.SwarmFromContext(ctx)
	if !ok {
		var err error
		group, err = agent.NewSwarmContext(ctx, workDir)
		if err != nil {
			return ctx, "", fmt.Errorf("start swarm: %w", err)
		}
		ctx = agent.WithSwarm(ctx, group)
	}
	instructions := fmt.Sprintf("Swarm %s. Coordinate this task with child agents using Task. Assign clear responsibilities, let agents exchange relevant findings, and review their results before integrating changes. Child agents use %s workspaces; the main agent remains in the project directory. Include the original project path %q as reference for agents in empty workspaces. Use Task status for each child's working directory and Git workspace_base_commit. Review changes against that baseline, check the current project for overlapping edits, and apply only the selected changes. In Bot mode, delegate integration and verification to a worker with the original project path. Keep each child workspace available until its results have been reviewed. Existing mode, role and tool permissions still apply; this command does not grant additional permissions.\n\nTask:\n%s", group.ID, group.WorkspaceMode, group.ProjectDir, task)
	return ctx, instructions, nil
}
