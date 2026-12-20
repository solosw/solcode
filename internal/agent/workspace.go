package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type WorkspaceMode string

const (
	WorkspaceShared   WorkspaceMode = "shared"
	WorkspaceWorktree WorkspaceMode = "worktree-per-agent"
	WorkspaceEmpty    WorkspaceMode = "empty-per-agent"
)

// SwarmContext is assigned by the host, never by Task's model-facing input.
type SwarmContext struct {
	ID            string
	ProjectDir    string
	WorkspaceMode WorkspaceMode
}

type swarmContextKey struct{}

func WithSwarm(ctx context.Context, group SwarmContext) context.Context {
	return context.WithValue(ctx, swarmContextKey{}, group)
}

func SwarmFromContext(ctx context.Context) (SwarmContext, bool) {
	group, ok := ctx.Value(swarmContextKey{}).(SwarmContext)
	return group, ok && group.ID != ""
}

func NewSwarmContext(ctx context.Context, projectDir string) (SwarmContext, error) {
	projectDir, err := filepath.Abs(projectDir)
	if err != nil {
		return SwarmContext{}, err
	}
	info, err := os.Stat(projectDir)
	if err != nil {
		return SwarmContext{}, err
	}
	if !info.IsDir() {
		return SwarmContext{}, fmt.Errorf("project is not a directory: %s", projectDir)
	}
	mode, err := detectWorkspaceMode(ctx, projectDir)
	if err != nil {
		return SwarmContext{}, err
	}
	return SwarmContext{ID: NewID("swarm"), ProjectDir: projectDir, WorkspaceMode: mode}, nil
}

func detectWorkspaceMode(ctx context.Context, projectDir string) (WorkspaceMode, error) {
	if _, err := exec.LookPath("git"); errors.Is(err, exec.ErrNotFound) {
		// Plain directories must remain usable without Git installed.
		for dir := projectDir; ; dir = filepath.Dir(dir) {
			if _, statErr := os.Stat(filepath.Join(dir, ".git")); statErr == nil {
				return "", fmt.Errorf("Git is required for a swarm in a Git project")
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return "", statErr
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
		return WorkspaceEmpty, nil
	}
	cmd := exec.CommandContext(ctx, "git", "-C", projectDir, "rev-parse", "--is-inside-work-tree")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err == nil && strings.TrimSpace(string(out)) == "true" {
		return WorkspaceWorktree, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil && strings.Contains(string(out), "not a git repository") {
		return WorkspaceEmpty, nil
	}
	if err == nil {
		return "", fmt.Errorf("swarm requires a Git working tree, not a bare repository")
	}
	return "", fmt.Errorf("detect Git workspace: %s: %w", strings.TrimSpace(string(out)), err)
}

// ProjectWorkDir is independent of the execution cwd. Old records used WorkDir
// for both, so they keep their original project scope.
func (cfg AgentConfig) ProjectWorkDir() string {
	if cfg.ProjectDir != "" {
		return cfg.ProjectDir
	}
	return cfg.WorkDir
}

func (status AgentStatus) ProjectWorkDir() string {
	if status.ProjectDir != "" {
		return status.ProjectDir
	}
	return status.WorkDir
}

type WorkspacePreparer func(context.Context, AgentConfig) (AgentConfig, error)

// SetWorkspacePreparer supplies the host's workspace implementation. It must
// resolve the actual cwd before the coordinator records or announces a run.
func (c *Coordinator) SetWorkspacePreparer(prepare WorkspacePreparer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.workspacePreparer = prepare
}

// NewLocalWorkspacePreparer creates persistent host directories and Git
// worktrees. This uses Git directly; it does not claim container isolation.
func NewLocalWorkspacePreparer(root string) WorkspacePreparer {
	return func(ctx context.Context, cfg AgentConfig) (AgentConfig, error) {
		if err := ctx.Err(); err != nil {
			return cfg, err
		}
		if cfg.SwarmID != "" && !ValidID(cfg.SwarmID) {
			return cfg, fmt.Errorf("invalid swarm identity")
		}
		if cfg.WorkspaceMode == "" && cfg.SwarmID == "" {
			cfg.WorkspaceMode = WorkspaceShared
		}
		switch cfg.WorkspaceMode {
		case WorkspaceShared:
			cfg.WorkDir = cfg.ProjectWorkDir()
			return cfg, nil
		case WorkspaceWorktree, WorkspaceEmpty:
			if !ValidID(string(cfg.ID)) {
				return cfg, fmt.Errorf("invalid agent identity")
			}
		default:
			return cfg, fmt.Errorf("invalid agent workspace mode: %q", cfg.WorkspaceMode)
		}
		// Give standalone private workspaces their own namespace without
		// assigning a message group or colliding with a previous agent ID.
		namespace := cfg.SwarmID
		if namespace == "" {
			namespace = NewID("workspace")
		}
		base := root
		if base == "" {
			configDir, err := os.UserConfigDir()
			if err != nil {
				return cfg, err
			}
			base = filepath.Join(configDir, "solcode", "workspaces")
		}
		project, err := filepath.Abs(cfg.ProjectWorkDir())
		if err != nil {
			return cfg, err
		}
		projectHash := sha256.Sum256([]byte(project))
		workspace, err := filepath.Abs(filepath.Join(base, fmt.Sprintf("%x", projectHash[:12]), namespace, string(cfg.ID), "workspace"))
		if err != nil {
			return cfg, err
		}
		if workspace == project || strings.HasPrefix(workspace, project+string(filepath.Separator)) {
			return cfg, fmt.Errorf("private workspace root must be outside the source project")
		}
		executionDir := workspace
		if cfg.WorkspaceMode == WorkspaceWorktree {
			prefix, err := workspaceGit(ctx, project, "rev-parse", "--show-prefix")
			if err != nil {
				return cfg, err
			}
			executionDir = filepath.Join(workspace, filepath.FromSlash(strings.TrimSpace(prefix)))
			commit, err := workspaceBaseline(ctx, project)
			if err != nil {
				return cfg, err
			}
			cfg.WorkspaceBaseCommit = strings.TrimSpace(commit)
			cfg.WorkspaceBranch = "solcode/" + namespace + "/" + string(cfg.ID)
		}
		if err := os.MkdirAll(filepath.Dir(workspace), 0700); err != nil {
			return cfg, err
		}
		if cfg.WorkspaceMode == WorkspaceWorktree {
			if _, err := workspaceGit(ctx, project, "-c", "core.hooksPath="+os.DevNull, "worktree", "add", "-b", cfg.WorkspaceBranch, workspace, cfg.WorkspaceBaseCommit); err != nil {
				return cfg, err
			}
			if err := os.MkdirAll(executionDir, 0700); err != nil {
				return cfg, err
			}
		} else if err := os.Mkdir(workspace, 0700); err != nil {
			return cfg, fmt.Errorf("create private workspace: %w", err)
		}
		cfg.ProjectDir, cfg.WorkDir = project, executionDir
		return cfg, nil
	}
}

func workspaceGit(ctx context.Context, project string, args ...string) (string, error) {
	return workspaceGitRun(ctx, project, nil, nil, args...)
}

func workspaceGitRun(ctx context.Context, project string, env []string, input io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", project}, args...)...)
	cmd.Env = append(append(os.Environ(), "LC_ALL=C"), env...)
	cmd.Stdin = input
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("git %s: %s: %w", strings.Join(args, " "), strings.TrimSpace(string(out)), err)
	}
	return string(out), nil
}

// workspaceBaseline writes an internal snapshot object, never a user-branch
// commit. All index updates use a private copy; HEAD, refs and the source index
// stay unchanged. Git objects are retained by the resulting child worktree.
func workspaceBaseline(ctx context.Context, project string) (string, error) {
	head, err := workspaceGit(ctx, project, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", err
	}
	root, err := workspaceGit(ctx, project, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	root = strings.TrimSpace(root)
	entries, err := workspaceGit(ctx, root, "ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	for _, entry := range strings.Split(entries, "\x00") {
		if strings.HasPrefix(entry, "160000 ") {
			return "", fmt.Errorf("swarm baseline does not support submodules")
		}
	}
	paths, err := workspaceGit(ctx, root, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	attrs, err := workspaceGitRun(ctx, root, nil, strings.NewReader(paths), "check-attr", "-z", "--stdin", "filter", "working-tree-encoding", "ident")
	if err != nil {
		return "", err
	}
	fields := strings.Split(strings.TrimSuffix(attrs, "\x00"), "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		if fields[i+2] != "unspecified" && fields[i+2] != "unset" {
			return "", fmt.Errorf("swarm baseline cannot reliably preserve Git filter attribute %s=%s on %q", fields[i+1], fields[i+2], fields[i])
		}
	}
	dirty, err := workspaceGit(ctx, root, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(dirty) == "" {
		return strings.TrimSpace(head), nil
	}
	dir, err := os.MkdirTemp("", "solcode-swarm-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	index := filepath.Join(dir, "index")
	env := []string{"GIT_INDEX_FILE=" + index}
	indexPath, err := workspaceGit(ctx, root, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(strings.TrimSpace(indexPath))
	if err == nil {
		if err := os.WriteFile(index, data, 0600); err != nil {
			return "", err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if _, err := workspaceGitRun(ctx, root, env, nil, "read-tree", strings.TrimSpace(head)); err != nil {
			return "", err
		}
	} else {
		return "", err
	}
	if _, err := workspaceGitRun(ctx, root, env, nil, "add", "--all", "--", "."); err != nil {
		return "", err
	}
	entries, err = workspaceGitRun(ctx, root, env, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	for _, entry := range strings.Split(entries, "\x00") {
		if strings.HasPrefix(entry, "160000 ") {
			return "", fmt.Errorf("swarm baseline does not support submodules or embedded Git repositories")
		}
	}
	tree, err := workspaceGitRun(ctx, root, env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	env = append(env, "GIT_AUTHOR_NAME=SolCode Snapshot", "GIT_AUTHOR_EMAIL=snapshot@solcode.invalid", "GIT_COMMITTER_NAME=SolCode Snapshot", "GIT_COMMITTER_EMAIL=snapshot@solcode.invalid")
	commit, err := workspaceGitRun(ctx, root, env, strings.NewReader("SolCode internal swarm input snapshot\n"), "-c", "commit.gpgSign=false", "commit-tree", strings.TrimSpace(tree), "-p", strings.TrimSpace(head))
	return strings.TrimSpace(commit), err
}

func (c *Coordinator) inheritWorkspace(ctx context.Context, cfg *AgentConfig) error {
	if cfg.ProjectDir == "" {
		cfg.ProjectDir = cfg.WorkDir
	}
	if cfg.ParentID != "" {
		parent, err := c.load(ctx, cfg.ParentID)
		if err == nil {
			if cfg.ProjectDir == parent.Config.WorkDir {
				cfg.ProjectDir = parent.Config.ProjectWorkDir()
			}
			if filepath.Clean(cfg.ProjectDir) != filepath.Clean(parent.Config.ProjectWorkDir()) {
				return fmt.Errorf("parent agent is outside the current project")
			}
			// A nested task always belongs to its creating agent's group.
			cfg.SwarmID, cfg.WorkspaceMode = parent.Config.SwarmID, parent.Config.WorkspaceMode
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	if group, ok := SwarmFromContext(ctx); ok {
		if filepath.Clean(group.ProjectDir) != filepath.Clean(cfg.ProjectDir) {
			return fmt.Errorf("swarm is outside the current project")
		}
		cfg.SwarmID = group.ID
		if cfg.WorkspaceMode == "" {
			cfg.WorkspaceMode = group.WorkspaceMode
		}
	}
	return nil
}
