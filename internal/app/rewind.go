package app

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"

	"github.com/solosw/solcode/internal/checkpoint"
	"github.com/solosw/solcode/internal/config"
	"github.com/solosw/solcode/internal/tool"
)

// checkpointState holds the active session's file snapshot store.
type checkpointState struct {
	mu      sync.Mutex
	store   *checkpoint.Store
	id      string
	dir     string
	workDir string
	// baseline is the workdir fingerprint taken at BeginTurn. Bash checkpoint
	// diffs compare against this turn-start snapshot so create-then-delete
	// temps within the turn are not recorded.
	baseline    map[string]tool.FileFingerprint
	unavailable map[string]bool // true: scan failure; false: intentionally ignored
	turn        int
}

func (a *App) checkpointSessionDir() string {
	if a == nil {
		return ""
	}
	dir := strings.TrimSpace(a.Config.Session.Dir)
	if dir == "" {
		dir = config.DefaultSessionDir(a.Config.WorkDir)
	}
	return dir
}

// ensureCheckpointStore opens a store without changing the active run. Queries
// for child or inactive sessions must not invalidate the parent checkpoint binding.
func (a *App) ensureCheckpointStore(sessionID, workDir string) (*checkpoint.Store, error) {
	if a == nil {
		return nil, fmt.Errorf("app is nil")
	}
	a.ckpt.mu.Lock()
	defer a.ckpt.mu.Unlock()
	return a.checkpointStoreLocked(sessionID, workDir)
}

func (a *App) checkpointStoreLocked(sessionID, workDir string) (*checkpoint.Store, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		sessionID = "main"
	}
	if workDir == "" {
		workDir = a.Config.WorkDir
	}
	dir := a.checkpointSessionDir()
	if dir == "" {
		return nil, fmt.Errorf("session dir is empty")
	}

	if a.ckpt.store != nil && a.ckpt.id == sessionID && a.ckpt.dir == dir && a.ckpt.workDir == workDir {
		return a.ckpt.store, nil
	}
	return checkpoint.NewStore(dir, sessionID, workDir, checkpoint.DefaultRetainTurns)
}

func (a *App) beginCheckpointTurn(sessionID, workDir, prompt string) (func(), error) {
	_, end, err := a.beginCheckpointRun(context.Background(), sessionID, workDir, prompt)
	return end, err
}

func (a *App) beginCheckpointRun(ctx context.Context, sessionID, workDir, prompt string) (context.Context, func(), error) {
	if a == nil {
		return nil, nil, fmt.Errorf("app is nil")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		sessionID = "main"
	}
	if workDir == "" {
		workDir = a.Config.WorkDir
	}
	a.ckpt.mu.Lock()
	store, err := a.checkpointStoreLocked(sessionID, workDir)
	if err != nil {
		a.ckpt.mu.Unlock()
		return nil, nil, err
	}
	turn, err := store.BeginTurn(prompt)
	if err == nil {
		a.ckpt.store = store
		a.ckpt.id = sessionID
		a.ckpt.dir = a.checkpointSessionDir()
		a.ckpt.workDir = workDir
		a.ckpt.baseline = nil
		a.ckpt.unavailable = nil
		a.ckpt.turn = turn
	}
	a.ckpt.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	end := func() {
		a.ckpt.mu.Lock()
		if a.ckpt.store == store && a.ckpt.turn == turn {
			a.ckpt.baseline = nil
			a.ckpt.unavailable = nil
		}
		a.ckpt.mu.Unlock()
		_ = store.EndTurn(turn)
	}
	unavailable := make(map[string]bool)
	snap, err := tool.SnapshotWorkDir(workDir, tool.FingerprintOptions{
		ExcludeDir:  store.Root(),
		Unavailable: func(path string) { unavailable[path] = true },
		Ignored:     func(path string) { unavailable[path] = false },
		ContentSink: func(path string, content io.Reader) error {
			return store.SaveBaseline(turn, path, content)
		},
	}, true)
	if err != nil {
		end()
		return nil, nil, err
	}
	a.ckpt.mu.Lock()
	if a.ckpt.store != store || a.ckpt.turn != turn {
		a.ckpt.mu.Unlock()
		end()
		return nil, nil, fmt.Errorf("checkpoint session changed during turn snapshot")
	}
	a.ckpt.baseline = snap
	a.ckpt.unavailable = unavailable
	a.ckpt.mu.Unlock()
	uctx := &tool.UseContext{}
	a.bindCheckpointTurn(uctx, store, turn, snap, unavailable, workDir)
	binding := checkpointBinding{
		baseline: uctx.FingerprintBaseline, excludeDir: uctx.FingerprintExcludeDir,
		capture: uctx.CaptureCheckpoint, prepare: uctx.PrepareCheckpoint,
		check: uctx.CheckCheckpoint, promote: uctx.CaptureBaselineCheckpoint,
		uncapture: uctx.UncaptureCheckpoint, paths: uctx.ListCheckpointPaths,
	}
	return context.WithValue(ctx, checkpointRunKey{}, binding), end, nil
}

type checkpointRunKey struct{}

// checkpointBinding contains only the turn identity and its file callbacks.
// Context values are inherited by detached child runs, including after cancellation.
type checkpointBinding struct {
	baseline   map[string]tool.FileFingerprint
	excludeDir string
	capture    func(string, *string)
	prepare    func(string, *string) error
	check      func() error
	promote    func(string, bool) error
	uncapture  func(string)
	paths      func() []string
}

func (a *App) bindRunCheckpoint(ctx context.Context, uctx *tool.UseContext) {
	binding, _ := ctx.Value(checkpointRunKey{}).(checkpointBinding)
	// A private workspace has no paths in the parent project snapshot.
	if uctx.ProjectDir != "" && filepath.Clean(uctx.WorkDir) != filepath.Clean(uctx.ProjectDir) {
		binding = checkpointBinding{check: binding.check}
	}
	uctx.FingerprintBaseline = binding.baseline
	uctx.FingerprintExcludeDir = binding.excludeDir
	uctx.CaptureCheckpoint = binding.capture
	uctx.PrepareCheckpoint = binding.prepare
	uctx.CheckCheckpoint = binding.check
	uctx.CaptureBaselineCheckpoint = binding.promote
	uctx.UncaptureCheckpoint = binding.uncapture
	uctx.ListCheckpointPaths = binding.paths
}

// bindCheckpoint takes one snapshot of the store, turn, map and callbacks. Old
// tools may finish after cancellation; their callbacks must never target a new turn.
func (a *App) bindCheckpoint(uctx *tool.UseContext) {
	a.ckpt.mu.Lock()
	store, turn, baseline, unavailable, workDir := a.ckpt.store, a.ckpt.turn, a.ckpt.baseline, a.ckpt.unavailable, a.ckpt.workDir
	a.ckpt.mu.Unlock()
	a.bindCheckpointTurn(uctx, store, turn, baseline, unavailable, workDir)
}

func (a *App) bindCheckpointTurn(uctx *tool.UseContext, store *checkpoint.Store, turn int, baseline map[string]tool.FileFingerprint, unavailable map[string]bool, workDir string) {
	uctx.FingerprintBaseline = baseline
	uctx.CaptureCheckpoint = nil
	uctx.PrepareCheckpoint = nil
	uctx.CheckCheckpoint = nil
	uctx.CaptureBaselineCheckpoint = nil
	uctx.UncaptureCheckpoint = nil
	uctx.ListCheckpointPaths = nil
	if store != nil {
		uctx.FingerprintExcludeDir = store.Root()
	}
	if baseline == nil {
		return
	}
	withTurn := func(fn func() error) error {
		a.ckpt.mu.Lock()
		defer a.ckpt.mu.Unlock()
		if a.ckpt.store != store || a.ckpt.turn != turn || a.ckpt.baseline == nil {
			return fmt.Errorf("checkpoint turn %d is no longer active", turn)
		}
		return fn()
	}
	uctx.CheckCheckpoint = func() error { return withTurn(func() error { return nil }) }
	captureTurnStart := func(path string) error {
		rel := path
		if filepath.IsAbs(path) {
			var err error
			rel, err = filepath.Rel(workDir, path)
			if err != nil {
				return err
			}
		}
		rel = filepath.Clean(rel)
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return fmt.Errorf("checkpoint path is outside workdir: %q", path)
		}
		if fp, ok := baseline[filepath.ToSlash(rel)]; ok && fp.Exists {
			return store.CaptureBaseline(turn, path, true)
		}
		for check := filepath.ToSlash(filepath.Clean(rel)); ; check = filepath.ToSlash(filepath.Dir(check)) {
			if _, excluded := unavailable[check]; excluded {
				return fmt.Errorf("turn-start content is unavailable for %q", path)
			}
			if check == "." || check == "/" {
				break
			}
		}
		return store.CaptureBaseline(turn, path, false)
	}
	prepare := func(path string, content *string) error {
		return withTurn(func() error {
			rel := path
			if filepath.IsAbs(path) {
				var err error
				rel, err = filepath.Rel(workDir, path)
				if err != nil {
					return err
				}
			}
			rel = filepath.Clean(rel)
			if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				// The store does not track outside paths; explicit tools previously still ran.
				return nil
			}
			if fp, ok := baseline[filepath.ToSlash(rel)]; ok && fp.Exists {
				return store.CaptureBaseline(turn, path, true)
			}
			if tool.FingerprintPathIgnored(workDir, path, store.Root()) {
				return store.Capture(path, content)
			}
			for check := filepath.ToSlash(rel); ; check = filepath.ToSlash(filepath.Dir(check)) {
				if unknown, ok := unavailable[check]; ok {
					if unknown {
						return fmt.Errorf("turn-start content is unavailable for %q", path)
					}
					return store.Capture(path, content)
				}
				if check == "." {
					break
				}
			}
			return captureTurnStart(path)
		})
	}
	uctx.PrepareCheckpoint = prepare
	uctx.CaptureCheckpoint = func(path string, content *string) { _ = prepare(path, content) }
	uctx.CaptureBaselineCheckpoint = func(path string, _ bool) error {
		return withTurn(func() error { return captureTurnStart(path) })
	}
	uctx.UncaptureCheckpoint = func(path string) {
		_ = withTurn(func() error {
			if tool.FingerprintPathIgnored(workDir, path, store.Root()) {
				return nil
			}
			rel, err := filepath.Rel(workDir, path)
			if err != nil {
				return err
			}
			for check := filepath.ToSlash(rel); ; check = filepath.ToSlash(filepath.Dir(check)) {
				if _, ok := unavailable[check]; ok {
					return nil
				}
				if check == "." {
					break
				}
			}
			return store.Uncapture(path)
		})
	}
	uctx.ListCheckpointPaths = func() []string {
		var files []string
		_ = withTurn(func() error { files = store.TurnFiles(turn); return nil })
		return files
	}
}

func (a *App) captureBaselineCheckpoint(path string, existed bool) error {
	a.ckpt.mu.Lock()
	store, turn := a.ckpt.store, a.ckpt.turn
	a.ckpt.mu.Unlock()
	if store == nil {
		return fmt.Errorf("checkpoint store is unavailable")
	}
	return store.CaptureBaseline(turn, path, existed)
}

func (a *App) fingerprintBaseline() map[string]tool.FileFingerprint {
	if a == nil {
		return nil
	}
	a.ckpt.mu.Lock()
	defer a.ckpt.mu.Unlock()
	return a.ckpt.baseline
}

func (a *App) captureCheckpoint(path string, content *string) {
	if a == nil {
		return
	}
	uctx := &tool.UseContext{}
	a.bindCheckpoint(uctx)
	if uctx.PrepareCheckpoint != nil {
		_ = uctx.PrepareCheckpoint(path, content)
	}
}

func (a *App) uncaptureCheckpoint(path string) {
	if a == nil {
		return
	}
	a.ckpt.mu.Lock()
	store := a.ckpt.store
	a.ckpt.mu.Unlock()
	if store == nil {
		return
	}
	_ = store.Uncapture(path)
}

func (a *App) listCheckpointPaths() []string {
	if a == nil {
		return nil
	}
	a.ckpt.mu.Lock()
	store := a.ckpt.store
	a.ckpt.mu.Unlock()
	if store == nil {
		return nil
	}
	_, files, ok := store.ActiveTurnInfo()
	if !ok {
		return nil
	}
	return files
}

// ListCheckpoints returns code-rewind anchors for a session.
func (a *App) ListCheckpoints(sessionID, workDir string) ([]checkpoint.Meta, error) {
	store, err := a.ensureCheckpointStore(sessionID, workDir)
	if err != nil {
		return nil, err
	}
	return store.List()
}

// NameCheckpoint labels a checkpoint. turn < 0 means the newest checkpoint.
func (a *App) NameCheckpoint(sessionID, workDir string, turn int, name string) (checkpoint.Meta, error) {
	store, err := a.ensureCheckpointStore(sessionID, workDir)
	if err != nil {
		return checkpoint.Meta{}, err
	}
	return store.SetName(turn, name)
}

// RewindCode restores workspace files to the start of the given checkpoint turn.
// Conversation history is not modified.
func (a *App) RewindCode(sessionID, workDir string, turn int) (checkpoint.RestoreResult, error) {
	store, err := a.ensureCheckpointStore(sessionID, workDir)
	if err != nil {
		return checkpoint.RestoreResult{}, err
	}
	return store.RestoreFiles(turn)
}

// RewindCodeByName restores workspace files for the checkpoint with the given label.
func (a *App) RewindCodeByName(sessionID, workDir, name string) (checkpoint.RestoreResult, int, error) {
	store, err := a.ensureCheckpointStore(sessionID, workDir)
	if err != nil {
		return checkpoint.RestoreResult{}, 0, err
	}
	turn, err := store.FindTurnByName(name)
	if err != nil {
		return checkpoint.RestoreResult{}, 0, err
	}
	result, err := store.RestoreFiles(turn)
	return result, turn, err
}
