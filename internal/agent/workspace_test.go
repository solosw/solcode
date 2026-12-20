package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type workspaceRunner struct{}

func (workspaceRunner) Run(_ context.Context, cfg AgentConfig) AgentResult {
	return AgentResult{Output: cfg.WorkDir}
}

func workspaceCoordinator(t *testing.T) *Coordinator {
	t.Helper()
	c := NewCoordinator(workspaceRunner{})
	c.SetWorkspacePreparer(NewLocalWorkspacePreparer(t.TempDir()))
	t.Cleanup(c.Close)
	return c
}

func workspaceRecord(t *testing.T, c *Coordinator, id AgentID, project string) *Record {
	t.Helper()
	result, err := c.Wait(t.Context(), id)
	if err != nil || result.Error != "" {
		t.Fatalf("wait: %+v %v", result, err)
	}
	r, err := c.Get(t.Context(), id, Scope{WorkDir: project})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func workspaceRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git not installed")
	}
	dir := t.TempDir()
	if _, err := workspaceGit(t.Context(), dir, "init"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "source.txt"), []byte("committed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := workspaceGit(t.Context(), dir, "add", "source.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := workspaceGit(t.Context(), dir, "-c", "user.name=SolCode Test", "-c", "user.email=test@example.invalid", "commit", "-m", "initial"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOrdinaryTaskSharesDirtyGitProject(t *testing.T) {
	project := workspaceRepo(t)
	if err := os.WriteFile(filepath.Join(project, "source.txt"), []byte("user edit"), 0600); err != nil {
		t.Fatal(err)
	}
	c := workspaceCoordinator(t)
	if _, err := c.Spawn(t.Context(), AgentConfig{ID: "ordinary", WorkDir: project}); err != nil {
		t.Fatal(err)
	}
	r := workspaceRecord(t, c, "ordinary", project)
	if r.Config.WorkDir != project || r.Config.WorkspaceMode != WorkspaceShared || r.Config.SwarmID != "" {
		t.Fatalf("ordinary task changed workspace: %+v", r.Config)
	}
}

func TestStandalonePrivateWorkspaceIdentityAndResume(t *testing.T) {
	for _, mode := range []WorkspaceMode{WorkspaceEmpty, WorkspaceWorktree} {
		t.Run(string(mode), func(t *testing.T) {
			project := t.TempDir()
			if mode == WorkspaceWorktree {
				project = workspaceRepo(t)
			}
			prepare := NewLocalWorkspacePreparer(t.TempDir())
			var previous AgentConfig
			// Independent coordinators may reuse an ID after the original run.
			for range 2 {
				c := NewCoordinator(workspaceRunner{})
				c.SetWorkspacePreparer(prepare)
				t.Cleanup(c.Close)
				cfg := AgentConfig{ID: "worker", WorkDir: project, WorkspaceMode: mode, AllowedTools: []string{"View"}}
				if _, err := c.Spawn(t.Context(), cfg); err != nil {
					t.Fatal(err)
				}
				r := workspaceRecord(t, c, cfg.ID, project)
				got := r.Config
				if got.SwarmID != "" || got.WorkspaceMode != mode || got.ProjectWorkDir() != project || got.WorkDir == project || got.WorkDir == previous.WorkDir || r.Status.WorkDir != got.WorkDir {
					t.Fatalf("wrong standalone workspace: %+v", got)
				}
				if _, err := c.Get(t.Context(), cfg.ID, Scope{WorkDir: got.WorkDir}); err == nil {
					t.Fatal("private directory granted project access")
				}
				if mode == WorkspaceWorktree {
					branch, err := workspaceGit(t.Context(), got.WorkDir, "branch", "--show-current")
					if err != nil || strings.TrimSpace(branch) != got.WorkspaceBranch || got.WorkspaceBranch == previous.WorkspaceBranch || got.WorkspaceBaseCommit == "" {
						t.Fatalf("worktree branch=%q config=%+v err=%v", branch, got, err)
					}
				} else if files, err := os.ReadDir(got.WorkDir); err != nil || len(files) != 0 {
					t.Fatalf("not an empty directory: %v %v", files, err)
				}
				cfg.SwarmID, cfg.WorkspaceMode = "different", WorkspaceShared
				cfg.AllowedTools = []string{"View", "Write"}
				if _, err := c.Resume(t.Context(), cfg); err != nil {
					t.Fatal(err)
				}
				resumed := workspaceRecord(t, c, cfg.ID, project).Config
				if resumed.WorkDir != got.WorkDir || resumed.WorkspaceMode != mode || resumed.SwarmID != "" || resumed.WorkspaceBranch != got.WorkspaceBranch || resumed.WorkspaceBaseCommit != got.WorkspaceBaseCommit || len(resumed.AllowedTools) != 1 || resumed.AllowedTools[0] != "View" {
					t.Fatalf("resume changed workspace or permissions: %+v", resumed)
				}
				previous = got
			}
		})
	}
}

func TestWorkspacePolicyIndependentOfSwarm(t *testing.T) {
	project := t.TempDir()
	group, err := NewSwarmContext(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	c := workspaceCoordinator(t)
	cfg := AgentConfig{ID: "shared", ProjectDir: project, WorkDir: t.TempDir(), WorkspaceMode: WorkspaceShared}
	if _, err := c.Spawn(WithSwarm(t.Context(), group), cfg); err != nil {
		t.Fatal(err)
	}
	r := workspaceRecord(t, c, cfg.ID, project)
	if r.Config.WorkDir != project || r.Config.WorkspaceMode != WorkspaceShared || r.Config.SwarmID != group.ID {
		t.Fatalf("explicit shared workspace did not retain group: %+v", r.Config)
	}
	if _, err := c.Spawn(t.Context(), AgentConfig{ID: "bad", WorkDir: project, WorkspaceMode: "../untrusted"}); err == nil {
		t.Fatal("arbitrary workspace path accepted")
	}
	if _, err := c.Spawn(t.Context(), AgentConfig{ID: "private", WorkDir: project, WorkspaceMode: WorkspaceEmpty}); err != nil {
		t.Fatal(err)
	}
	private := workspaceRecord(t, c, "private", project).Config
	if _, err := c.Spawn(WithSwarm(t.Context(), group), AgentConfig{ID: "nested", ParentID: private.ID, WorkDir: private.WorkDir, WorkspaceMode: WorkspaceShared}); err != nil {
		t.Fatal(err)
	}
	nested := workspaceRecord(t, c, "nested", project).Config
	if nested.SwarmID != "" || nested.WorkspaceMode != WorkspaceEmpty || nested.WorkDir == private.WorkDir || nested.ProjectWorkDir() != project {
		t.Fatalf("nested agent escaped inherited policy: %+v", nested)
	}
	if err := os.Remove(private.WorkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resume(t.Context(), AgentConfig{ID: private.ID, WorkDir: project}); err == nil || !strings.Contains(err.Error(), "restore agent workspace") {
		t.Fatalf("standalone missing workspace was not rejected: %v", err)
	}
}

func TestSwarmPlainDirectoryIsolationResumeAndScope(t *testing.T) {
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "reference.txt"), []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	group, err := NewSwarmContext(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	if group.WorkspaceMode != WorkspaceEmpty {
		t.Fatalf("mode: %s", group.WorkspaceMode)
	}
	c := workspaceCoordinator(t)
	ctx := WithSwarm(t.Context(), group)
	var previous string
	for _, id := range []AgentID{"first", "second"} {
		if _, err := c.Spawn(ctx, AgentConfig{ID: id, WorkDir: project}); err != nil {
			t.Fatal(err)
		}
		r := workspaceRecord(t, c, id, project)
		if r.Config.WorkDir == project || r.Config.WorkDir == previous || r.Status.WorkDir != r.Config.WorkDir || r.Status.ProjectWorkDir() != project {
			t.Fatalf("workspace mapping: %+v", r.Config)
		}
		files, err := os.ReadDir(r.Config.WorkDir)
		if err != nil || len(files) != 0 {
			t.Fatalf("private workspace is not empty: %v %v", files, err)
		}
		if _, err := c.Get(t.Context(), id, Scope{WorkDir: r.Config.WorkDir}); err == nil {
			t.Fatal("execution directory incorrectly granted project access")
		}
		if _, err := c.Get(t.Context(), id, Scope{WorkDir: t.TempDir()}); err == nil {
			t.Fatal("unrelated project granted access")
		}
		previous = r.Config.WorkDir
	}
	sentinel := filepath.Join(previous, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	// Resuming from an ordinary parent cannot replace the original group/policy.
	if _, err := c.Resume(t.Context(), AgentConfig{ID: "second", WorkDir: project, WorkspaceMode: WorkspaceShared}); err != nil {
		t.Fatal(err)
	}
	r := workspaceRecord(t, c, "second", project)
	if r.Config.WorkDir != previous || r.Config.SwarmID != group.ID || r.Config.WorkspaceMode != WorkspaceEmpty {
		t.Fatalf("resume replaced workspace: %+v", r.Config)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatal(err)
	}
}

func TestSwarmNestedTasksInheritCreatingGroup(t *testing.T) {
	project := t.TempDir()
	group, err := NewSwarmContext(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	c := workspaceCoordinator(t)
	if _, err := c.Spawn(WithSwarm(t.Context(), group), AgentConfig{ID: "parent", WorkDir: project}); err != nil {
		t.Fatal(err)
	}
	parent := workspaceRecord(t, c, "parent", project)
	other, err := NewSwarmContext(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	// The creating child's recorded policy wins over a different ambient group.
	if _, err := c.Spawn(WithSwarm(t.Context(), other), AgentConfig{ID: "nested", ParentID: "parent", WorkDir: parent.Config.WorkDir}); err != nil {
		t.Fatal(err)
	}
	r := workspaceRecord(t, c, "nested", project)
	if r.Config.SwarmID != group.ID || r.Config.WorkspaceMode != WorkspaceEmpty || r.Config.WorkDir == parent.Config.WorkDir || r.Config.ProjectWorkDir() != project {
		t.Fatalf("nested policy: %+v", r.Config)
	}
	if _, err := c.Spawn(t.Context(), AgentConfig{ID: "ordinary", WorkDir: project}); err != nil {
		t.Fatal(err)
	}
	ordinary := workspaceRecord(t, c, "ordinary", project)
	if ordinary.Config.WorkspaceMode != WorkspaceShared {
		t.Fatal("ambient swarm leaked into ordinary task")
	}
}

func TestSwarmGitWorktreeUsesCleanHEAD(t *testing.T) {
	project := workspaceRepo(t)
	group, err := NewSwarmContext(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	if group.WorkspaceMode != WorkspaceWorktree {
		t.Fatalf("mode: %s", group.WorkspaceMode)
	}
	c := workspaceCoordinator(t)
	ctx := WithSwarm(t.Context(), group)
	if _, err := c.Spawn(ctx, AgentConfig{ID: "worker", WorkDir: project}); err != nil {
		t.Fatal(err)
	}
	r := workspaceRecord(t, c, "worker", project)
	head, err := workspaceGit(t.Context(), project, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if r.Config.WorkspaceBaseCommit != strings.TrimSpace(head) || r.Config.WorkspaceBranch == "" {
		t.Fatal("clean worktree did not use HEAD directly")
	}
	if err := os.WriteFile(filepath.Join(r.Config.WorkDir, "source.txt"), []byte("child edit"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(project, "source.txt"))
	if err != nil || string(data) != "committed" {
		t.Fatalf("child modified source: %s %v", data, err)
	}
}

func TestWorkspacePreparerRunsBeforeStartedEvent(t *testing.T) {
	project, private := t.TempDir(), t.TempDir()
	group, err := NewSwarmContext(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithSwarm(t.Context(), group)
	c := workspaceCoordinator(t)
	c.SetWorkspacePreparer(func(_ context.Context, cfg AgentConfig) (AgentConfig, error) { cfg.WorkDir = private; return cfg, nil })
	started := make(chan AgentStatus, 1)
	c.SetEventHandler(func(event Event) {
		if event.Kind == EventStarted {
			started <- event.Status
		}
	})
	if _, err := c.Spawn(ctx, AgentConfig{ID: "worker", WorkDir: project}); err != nil {
		t.Fatal(err)
	}
	status := <-started
	if status.WorkDir != private || status.ProjectWorkDir() != project {
		t.Fatalf("start event announced wrong directory: %+v", status)
	}
	r := workspaceRecord(t, c, "worker", project)
	if r.Config.WorkDir != private {
		t.Fatal("prepared directory was not persisted")
	}
}

func TestLegacyWorkspaceRecordResumesShared(t *testing.T) {
	project := t.TempDir()
	c := workspaceCoordinator(t)
	if _, err := c.Spawn(t.Context(), AgentConfig{ID: "legacy", WorkDir: project}); err != nil {
		t.Fatal(err)
	}
	workspaceRecord(t, c, "legacy", project)
	c.mu.Lock()
	c.agents["legacy"].record.Config.ProjectDir = ""
	c.agents["legacy"].record.Config.WorkspaceMode = ""
	c.agents["legacy"].record.Status.ProjectDir = ""
	c.mu.Unlock()
	group, err := NewSwarmContext(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resume(WithSwarm(t.Context(), group), AgentConfig{ID: "legacy", WorkDir: project}); err != nil {
		t.Fatal(err)
	}
	r := workspaceRecord(t, c, "legacy", project)
	if r.Config.WorkDir != project || r.Config.SwarmID != "" || r.Config.WorkspaceMode != WorkspaceShared {
		t.Fatalf("legacy workspace changed on resume: %+v", r.Config)
	}
}

func TestSwarmGitSubdirectoryKeepsRelativeExecutionDirectory(t *testing.T) {
	repo := workspaceRepo(t)
	project := filepath.Join(repo, "component")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "input.txt"), []byte("input"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := workspaceGit(t.Context(), repo, "add", "component"); err != nil {
		t.Fatal(err)
	}
	if _, err := workspaceGit(t.Context(), repo, "-c", "user.name=SolCode Test", "-c", "user.email=test@example.invalid", "commit", "-m", "component"); err != nil {
		t.Fatal(err)
	}
	group, err := NewSwarmContext(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	c := workspaceCoordinator(t)
	if _, err := c.Spawn(WithSwarm(t.Context(), group), AgentConfig{ID: "component-worker", WorkDir: project}); err != nil {
		t.Fatal(err)
	}
	r := workspaceRecord(t, c, "component-worker", project)
	data, err := os.ReadFile(filepath.Join(r.Config.WorkDir, "input.txt"))
	if err != nil || string(data) != "input" || filepath.Base(r.Config.WorkDir) != "component" {
		t.Fatalf("subdirectory cwd changed: %s %s %v", r.Config.WorkDir, data, err)
	}
}

func TestSwarmPlainDirectoryDoesNotRequireGit(t *testing.T) {
	project := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	group, err := NewSwarmContext(t.Context(), project)
	if err != nil || group.WorkspaceMode != WorkspaceEmpty {
		t.Fatalf("plain workspace depends on Git: %+v %v", group, err)
	}
}

func TestSwarmResumeDoesNotRecreateMissingWorkspace(t *testing.T) {
	project := t.TempDir()
	group, err := NewSwarmContext(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	c := workspaceCoordinator(t)
	if _, err := c.Spawn(WithSwarm(t.Context(), group), AgentConfig{ID: "worker", WorkDir: project}); err != nil {
		t.Fatal(err)
	}
	r := workspaceRecord(t, c, "worker", project)
	if err := os.Remove(r.Config.WorkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resume(t.Context(), AgentConfig{ID: "worker", WorkDir: project}); err == nil || !strings.Contains(err.Error(), "restore agent workspace") {
		t.Fatalf("missing workspace was silently replaced: %v", err)
	}
	if _, err := os.Stat(r.Config.WorkDir); !os.IsNotExist(err) {
		t.Fatalf("resume recreated private directory: %v", err)
	}
}

func TestSwarmDirtyGitSnapshotPreservesSourceAndResumeBaseline(t *testing.T) {
	project := workspaceRepo(t)
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(project, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := workspaceGit(t.Context(), project, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, name := range []string{"unstaged.txt", "removed.txt", "deleted.txt"} {
		write(name, "original")
	}
	write(".gitignore", "ignored.log\n")
	git("add", ".")
	git("-c", "user.name=SolCode Test", "-c", "user.email=test@example.invalid", "commit", "-m", "snapshot fixture")
	write("source.txt", "staged source")
	write("added.txt", "staged addition")
	git("add", "source.txt", "added.txt")
	write("source.txt", "final source")
	write("added.txt", "final addition")
	write("unstaged.txt", "final unstaged")
	git("rm", "removed.txt")
	if err := os.Remove(filepath.Join(project, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	write("untracked.txt", "untracked content")
	write("ignored.log", "ignored content")
	// Force a split index too: a private copy must not disturb its source.
	git("update-index", "--split-index")
	indexPath := strings.TrimSpace(git("rev-parse", "--path-format=absolute", "--git-path", "index"))
	beforeIndex, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	head, branch := git("rev-parse", "HEAD"), git("symbolic-ref", "HEAD")
	staged, unstaged, status := git("diff", "--cached", "--binary"), git("diff", "--binary"), git("status", "--porcelain=v1", "-z", "--untracked-files=all")
	group, err := NewSwarmContext(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	c := workspaceCoordinator(t)
	ctx := WithSwarm(t.Context(), group)
	var first *Record
	for _, id := range []AgentID{"first", "second"} {
		if _, err := c.Spawn(ctx, AgentConfig{ID: id, WorkDir: project}); err != nil {
			t.Fatal(err)
		}
		r := workspaceRecord(t, c, id, project)
		if first == nil {
			first = r
		}
		if r.Config.WorkspaceBaseCommit == strings.TrimSpace(head) {
			t.Fatal("dirty baseline incorrectly used HEAD")
		}
		if r.Status.WorkspaceBaseCommit != r.Config.WorkspaceBaseCommit {
			t.Fatal("child status omitted its review baseline")
		}
		childHEAD, err := workspaceGit(t.Context(), r.Config.WorkDir, "rev-parse", "HEAD")
		if err != nil || strings.TrimSpace(childHEAD) != r.Config.WorkspaceBaseCommit {
			t.Fatalf("snapshot does not match child HEAD: %s %v", childHEAD, err)
		}
		parent := git("rev-parse", r.Config.WorkspaceBaseCommit+"^")
		if parent != head {
			t.Fatal("snapshot parent is not original HEAD")
		}
		for name, want := range map[string]string{"source.txt": "final source", "added.txt": "final addition", "unstaged.txt": "final unstaged", "untracked.txt": "untracked content"} {
			data, err := os.ReadFile(filepath.Join(r.Config.WorkDir, name))
			if err != nil || string(data) != want {
				t.Fatalf("%s missing final input %s: %q %v", id, name, data, err)
			}
		}
		for _, name := range []string{"removed.txt", "deleted.txt", "ignored.log"} {
			if _, err := os.Stat(filepath.Join(r.Config.WorkDir, name)); !os.IsNotExist(err) {
				t.Fatalf("%s unexpectedly copied %s: %v", id, name, err)
			}
		}
	}
	if git("rev-parse", "HEAD") != head || git("symbolic-ref", "HEAD") != branch || git("rev-parse", strings.TrimSpace(branch)) != head {
		t.Fatal("source HEAD or branch moved")
	}
	if git("diff", "--cached", "--binary") != staged || git("diff", "--binary") != unstaged || git("status", "--porcelain=v1", "-z", "--untracked-files=all") != status {
		t.Fatal("source staged/unstaged/untracked state changed")
	}
	afterIndex, err := os.ReadFile(indexPath)
	if err != nil || !bytes.Equal(beforeIndex, afterIndex) {
		t.Fatal("source index bytes changed")
	}
	for name, want := range map[string]string{"source.txt": "final source", "added.txt": "final addition", "unstaged.txt": "final unstaged", "untracked.txt": "untracked content", "ignored.log": "ignored content"} {
		data, err := os.ReadFile(filepath.Join(project, name))
		if err != nil || string(data) != want {
			t.Fatalf("source file changed: %s %q %v", name, data, err)
		}
	}
	write("source.txt", "later source edit")
	if _, err := c.Resume(t.Context(), AgentConfig{ID: "first", WorkDir: project}); err != nil {
		t.Fatal(err)
	}
	resumed := workspaceRecord(t, c, "first", project)
	if resumed.Config.WorkspaceBaseCommit != first.Config.WorkspaceBaseCommit || resumed.Config.WorkDir != first.Config.WorkDir {
		t.Fatal("resume replaced original snapshot baseline")
	}
}

func TestSwarmSnapshotRejectsOnlyUnsupportedGitInputs(t *testing.T) {
	for _, kind := range []string{"submodule", "filter", "ignored-filter"} {
		t.Run(kind, func(t *testing.T) {
			project := workspaceRepo(t)
			if kind == "submodule" {
				head, err := workspaceGit(t.Context(), project, "rev-parse", "HEAD")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := workspaceGit(t.Context(), project, "update-index", "--add", "--cacheinfo", "160000,"+strings.TrimSpace(head)+",module"); err != nil {
					t.Fatal(err)
				}
			} else {
				pattern := "source.txt"
				if kind == "ignored-filter" {
					pattern = "ignored.log"
					if err := os.WriteFile(filepath.Join(project, ".gitignore"), []byte("ignored.log\n"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(project, "ignored.log"), []byte("ignored"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(project, ".gitattributes"), []byte(pattern+" filter=unsupported\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := workspaceBaseline(t.Context(), project)
			if kind == "ignored-filter" {
				if err != nil {
					t.Fatalf("ignored input unnecessarily blocked snapshot: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), kind) {
				t.Fatalf("missing specific %s error: %v", kind, err)
			}
		})
	}
}

func TestSwarmSnapshotCleansPrivateIndexOnFailureAndCancellation(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("requires a POSIX shell for Git failure injection")
	}
	for _, mode := range []string{"failure", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			project := workspaceRepo(t)
			if err := os.WriteFile(filepath.Join(project, "new.txt"), []byte("private input"), 0600); err != nil {
				t.Fatal(err)
			}
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			indexPath, err := workspaceGit(t.Context(), project, "rev-parse", "--path-format=absolute", "--git-path", "index")
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(strings.TrimSpace(indexPath))
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			marker := filepath.Join(t.TempDir(), "index-path")
			script := "#!/bin/sh\ncase \" $* \" in *\" write-tree \"*)\n  printf '%s' \"$GIT_INDEX_FILE\" > \"$SOLCODE_TEST_INDEX_MARKER\"\n  if [ \"$SOLCODE_TEST_INDEX_MODE\" = cancel ]; then exec sleep 30; fi\n  exit 41\n;; esac\nexec \"$SOLCODE_TEST_REAL_GIT\" \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SOLCODE_TEST_REAL_GIT", realGit)
			t.Setenv("SOLCODE_TEST_INDEX_MARKER", marker)
			t.Setenv("SOLCODE_TEST_INDEX_MODE", mode)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := workspaceBaseline(ctx, project); done <- err }()
			deadline := time.After(5 * time.Second)
			var private []byte
			for len(private) == 0 {
				private, _ = os.ReadFile(marker)
				if len(private) != 0 {
					break
				}
				select {
				case <-deadline:
					t.Fatal("Git did not reach write-tree")
				case <-time.After(10 * time.Millisecond):
				}
			}
			if mode == "cancel" {
				cancel()
			}
			select {
			case err := <-done:
				if err == nil || (mode == "cancel" && !errors.Is(err, context.Canceled)) {
					t.Fatalf("unexpected failure result: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("snapshot did not stop after failure/cancellation")
			}
			if _, err := os.Stat(filepath.Dir(string(private))); !os.IsNotExist(err) {
				t.Fatalf("private index directory leaked: %s %v", private, err)
			}
			after, err := os.ReadFile(strings.TrimSpace(indexPath))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("failure/cancellation changed source index")
			}
		})
	}
}
