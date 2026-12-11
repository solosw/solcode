package scion

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	scionagent "github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

const NativeRuntimeName = "solcode-process"
const nativeLogLimit = 64 * 1024

var ErrUnsupported = errors.New("operation is unsupported by the native process runtime")

// DeliveryHandler must return success only after the worker acknowledges the
// request. Writing to its input pipe alone is not delivery confirmation.
type DeliveryHandler func(context.Context, string, *agentcontrol.DeliverRequest) (int, agentcontrol.DeliverResponse, error)

// NativeRuntime implements Scion's runtime contract with owned host processes.
// It provides directory separation, not a filesystem or credential sandbox.
type NativeRuntime struct {
	mu         sync.Mutex
	executable string
	args       []string
	processes  map[string]*nativeProcess
	closed     bool
	delivery   DeliveryHandler
}

var _ scionruntime.Runtime = (*NativeRuntime)(nil)
var _ scionagent.ConduitDeliverer = (*NativeRuntime)(nil)

type nativeProcess struct {
	cmd           *exec.Cmd
	pid           int
	config        scionruntime.RunConfig
	connection    *Connection
	logs          tailBuffer
	exitErr       error // guarded by NativeRuntime.mu
	stopped       bool
	signalMu      sync.Mutex
	signalsClosed bool
	cleanupErr    error // published by closing connection.done
}

// Connection carries the worker's private JSON protocol. Stdout is never read
// into logs; stderr is bounded separately. The caller owns reading Stdout.
type Connection struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	Done   <-chan struct{}
	input  *os.File
	gate   chan struct{}
	done   chan struct{}
	wait   func() error
}

func (c *Connection) Wait() error { <-c.done; return c.wait() }
func (c *Connection) WriteJSON(value any) error {
	return c.WriteJSONContext(context.Background(), value)
}
func (c *Connection) WriteJSONContext(ctx context.Context, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return io.ErrClosedPipe
	case <-c.gate:
	}
	defer func() { c.gate <- struct{}{} }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := c.input.SetWriteDeadline(deadline); err != nil {
			return err
		}
	}
	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = c.input.SetWriteDeadline(time.Now()); close(finished) })
	_, err = c.input.Write(data)
	if !stop() {
		<-finished
	}
	_ = c.input.SetWriteDeadline(time.Time{})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if deadline, ok := ctx.Deadline(); ok && errors.Is(err, os.ErrDeadlineExceeded) && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return err
}

func NewNativeRuntime(executable string, args []string) (*NativeRuntime, error) {
	switch runtime.GOOS {
	case "darwin", "linux", "windows":
	default:
		return nil, fmt.Errorf("%w: native process lifecycle on %s", ErrUnsupported, runtime.GOOS)
	}
	path, err := exec.LookPath(executable)
	if err != nil {
		return nil, fmt.Errorf("native worker executable: %w", err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !nativeExecutable(info.Mode()) {
		return nil, fmt.Errorf("native worker is not an executable file: %s", path)
	}
	return &NativeRuntime{executable: path, args: slices.Clone(args), processes: make(map[string]*nativeProcess)}, nil
}

func (p *nativeProcess) signal(force bool) error {
	p.signalMu.Lock()
	defer p.signalMu.Unlock()
	if p.signalsClosed {
		return nil
	}
	return killNativeProcess(p.pid, force)
}

func (r *NativeRuntime) Name() string       { return NativeRuntimeName }
func (r *NativeRuntime) Executable() string { return r.executable }

func (r *NativeRuntime) Run(ctx context.Context, cfg scionruntime.RunConfig) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if cfg.Name == "" || cfg.Labels[api.LabelRunID] == "" {
		return "", fmt.Errorf("native runs require a name and %s", api.LabelRunID)
	}
	if cfg.Workspace == "" || !filepath.IsAbs(cfg.Workspace) {
		return "", fmt.Errorf("native workspace must be an absolute directory")
	}
	if len(cfg.CommandArgs) != 0 {
		return "", fmt.Errorf("%w: worker arguments are host-owned", ErrUnsupported)
	}
	if len(cfg.Volumes) != 0 || cfg.GitClone != nil {
		return "", fmt.Errorf("%w: container volume or clone configuration", ErrUnsupported)
	}
	if cfg.Image != "" {
		exists, err := r.ImageExists(ctx, cfg.Image)
		if err != nil {
			return "", err
		}
		if !exists {
			return "", fmt.Errorf("native image must name the configured worker executable")
		}
	}
	info, err := os.Stat(cfg.Workspace)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("native workspace is not a directory")
	}
	cfg.Labels = maps.Clone(cfg.Labels)
	cfg.Labels["scion.name"] = cfg.Name
	cfg.Env = mergeEnv(os.Environ(), cfg.Env)
	cfg.Annotations = maps.Clone(cfg.Annotations)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return "", fmt.Errorf("native runtime is closed")
	}
	for _, p := range r.processes {
		if sameNativeAgent(p.config, cfg) && !processEnded(p) {
			return "", fmt.Errorf("%w: %s", scionruntime.ErrRunConflict, cfg.Name)
		}
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	id := "process-" + hex.EncodeToString(nonce[:])
	cmd := exec.Command(r.executable, r.args...)
	cmd.Dir, cmd.Env = cfg.Workspace, cfg.Env
	cmd.WaitDelay = time.Second
	configureNativeProcess(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	output, writer, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return "", err
	}
	cmd.Stdout = writer
	done := make(chan struct{})
	conn := &Connection{Stdin: stdin, Stdout: output, Done: done, input: stdin.(*os.File), gate: make(chan struct{}, 1), done: done}
	conn.gate <- struct{}{}
	p := &nativeProcess{cmd: cmd, config: cfg, connection: conn}
	cmd.Stderr = &p.logs
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = output.Close()
		_ = writer.Close()
		return "", fmt.Errorf("start native worker: %w", err)
	}
	p.pid = cmd.Process.Pid
	if r.delivery != nil {
		cfg.Labels[scionagent.LabelConduitDeliver] = "true"
		p.config.Labels = cfg.Labels
	}
	conn.wait = func() error { r.mu.Lock(); defer r.mu.Unlock(); return p.exitErr }
	r.processes[id] = p
	go func() {
		err := p.wait()
		_ = writer.Close()
		_ = stdin.Close()
		r.mu.Lock()
		p.exitErr = err
		close(done)
		r.mu.Unlock()
	}()
	go func() {
		var timer *time.Timer
		var deadline <-chan time.Time
		if !cfg.RunDeadline.IsZero() {
			timer = time.NewTimer(time.Until(cfg.RunDeadline))
			deadline = timer.C
			defer timer.Stop()
		}
		select {
		case <-done:
			return
		case <-ctx.Done():
		case <-deadline:
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.Stop(stopCtx, scionruntime.RunRef{ID: id, RunID: cfg.Labels[api.LabelRunID]})
	}()
	return id, nil
}

func sameNativeAgent(a, b scionruntime.RunConfig) bool {
	return a.Name == b.Name && a.Labels["scion.project_id"] == b.Labels["scion.project_id"] && a.Labels["scion.project_path"] == b.Labels["scion.project_path"]
}
func processEnded(p *nativeProcess) bool {
	select {
	case <-p.connection.done:
		return true
	default:
		return false
	}
}
func (r *NativeRuntime) lookup(id string) (*nativeProcess, error) {
	p := r.processes[id]
	if p == nil {
		return nil, fmt.Errorf("native process not found: %s", id)
	}
	return p, nil
}
func (r *NativeRuntime) Connection(id string) (*Connection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, err := r.lookup(id)
	if err != nil {
		return nil, err
	}
	return p.connection, nil
}
func (r *NativeRuntime) SendJSON(ctx context.Context, id, runID string, value any) error {
	r.mu.Lock()
	p, err := r.lookup(id)
	if err == nil && p.config.Labels[api.LabelRunID] != runID {
		err = scionruntime.ErrRunMismatch
	}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	return p.connection.WriteJSONContext(ctx, value)
}
func (r *NativeRuntime) Stop(ctx context.Context, ref scionruntime.RunRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	p, err := r.lookup(ref.ID)
	if err != nil {
		r.mu.Unlock()
		return err
	}
	if ref.RunID == "" || p.config.Labels[api.LabelRunID] != ref.RunID {
		r.mu.Unlock()
		return scionruntime.ErrRunMismatch
	}
	if processEnded(p) {
		r.mu.Unlock()
		return p.cleanupErr
	}
	if !p.stopped {
		p.stopped = true
		err = p.signal(false)
	}
	r.mu.Unlock()
	// A group containing only an exiting leader can reject a signal. Await
	// its owned wait result; a still-live group must retain the signal error.
	signalErr := err
	timeout := ref.StopTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-p.connection.done:
		return p.cleanupErr
	case <-ctx.Done():
		return errors.Join(signalErr, p.signal(true), ctx.Err())
	case <-timer.C:
		if signalErr != nil {
			return signalErr
		}
		if err := p.signal(true); err != nil {
			return err
		}
	}
	select {
	case <-p.connection.done:
		return p.cleanupErr
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (r *NativeRuntime) Delete(ctx context.Context, ref scionruntime.RunRef) error {
	if err := r.Stop(ctx, ref); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p, err := r.lookup(ref.ID)
	if err != nil {
		return err
	}
	if p.config.Labels[api.LabelRunID] != ref.RunID {
		return scionruntime.ErrRunMismatch
	}
	_ = p.connection.Stdout.Close()
	delete(r.processes, ref.ID)
	return nil
}
func (r *NativeRuntime) List(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]api.AgentInfo, 0, len(r.processes))
	for id, p := range r.processes {
		matches := true
		for key, value := range filter {
			if p.config.Labels[key] != value {
				matches = false
				break
			}
		}
		if !matches {
			continue
		}
		phase := "running"
		var exitCode *int
		if processEnded(p) {
			phase = "stopped"
			if p.exitErr != nil && !p.stopped {
				phase = "error"
			}
			code := p.cmd.ProcessState.ExitCode()
			exitCode = &code
		}
		out = append(out, api.AgentInfo{ID: p.config.Labels[api.LabelAgentID], ContainerID: id, RunID: p.config.Labels[api.LabelRunID], Name: p.config.Name, Slug: p.config.Name, ProjectID: p.config.Labels["scion.project_id"], Labels: maps.Clone(p.config.Labels), Annotations: maps.Clone(p.config.Annotations), Phase: phase, ExitCode: exitCode, Image: r.executable})
	}
	slices.SortFunc(out, func(a, b api.AgentInfo) int { return strings.Compare(a.ContainerID, b.ContainerID) })
	return out, nil
}
func (r *NativeRuntime) GetLogs(ctx context.Context, id string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	r.mu.Lock()
	p, err := r.lookup(id)
	r.mu.Unlock()
	if err != nil {
		return "", err
	}
	return p.logs.String(), nil
}
func (r *NativeRuntime) GetWorkspacePath(ctx context.Context, id string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p, err := r.lookup(id)
	if err != nil {
		return "", err
	}
	return p.config.Workspace, nil
}
func (r *NativeRuntime) Attach(context.Context, string) error {
	return fmt.Errorf("%w: native workers use a private protocol, not a terminal", ErrUnsupported)
}
func (r *NativeRuntime) ExecUser() string {
	current, err := user.Current()
	if err != nil {
		return ""
	}
	return current.Username
}
func (r *NativeRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	path, err := filepath.EvalSymlinks(image)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if path != r.executable {
		return false, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular() && nativeExecutable(info.Mode()), nil
}
func (r *NativeRuntime) ImageID(ctx context.Context, image string) (string, error) {
	exists, err := r.ImageExists(ctx, image)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("native executable not found: %s", image)
	}
	file, err := os.Open(r.executable)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}
func (r *NativeRuntime) PullImage(context.Context, string) error {
	return fmt.Errorf("%w: native executables are installed by the host", ErrUnsupported)
}
func (r *NativeRuntime) RemoveImage(context.Context, string) error {
	return fmt.Errorf("%w: cannot remove the host executable", ErrUnsupported)
}
func (r *NativeRuntime) Exec(ctx context.Context, id string, args []string) (string, error) {
	return r.ExecWithStdin(ctx, id, args, nil)
}
func (r *NativeRuntime) ExecWithStdin(ctx context.Context, id string, args []string, input io.Reader) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("native exec command is empty")
	}
	r.mu.Lock()
	p, err := r.lookup(id)
	if err == nil && processEnded(p) {
		err = fmt.Errorf("native process has exited")
	}
	r.mu.Unlock()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdin = p.config.Workspace, p.config.Env, input
	configureNativeProcess(cmd)
	cmd.WaitDelay = time.Second
	var logs tailBuffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		return "", err
	}
	owned := &nativeProcess{cmd: cmd, pid: cmd.Process.Pid}
	err = owned.wait()
	return logs.String(), err
}
func (r *NativeRuntime) SetDeliveryHandler(handler DeliveryHandler) {
	r.mu.Lock()
	r.delivery = handler
	r.mu.Unlock()
}
func (r *NativeRuntime) DeliverMessage(ctx context.Context, id string, req *agentcontrol.DeliverRequest) (int, agentcontrol.DeliverResponse, error) {
	r.mu.Lock()
	handler := r.delivery
	r.mu.Unlock()
	if handler == nil {
		return 0, agentcontrol.DeliverResponse{}, fmt.Errorf("%w: no native message handler", ErrUnsupported)
	}
	return handler(ctx, id, req)
}
func NewNativeManager(r *NativeRuntime, handler DeliveryHandler) *scionagent.AgentManager {
	r.SetDeliveryHandler(handler)
	manager := scionagent.NewManager(r).(*scionagent.AgentManager)
	manager.SetConduitDeliverer(r)
	manager.SetConduitDeliverRuntimes([]string{r.Name()})
	return manager
}
func (r *NativeRuntime) Close(ctx context.Context) error {
	r.mu.Lock()
	r.closed = true
	refs := make([]scionruntime.RunRef, 0, len(r.processes))
	for id, p := range r.processes {
		refs = append(refs, scionruntime.RunRef{ID: id, RunID: p.config.Labels[api.LabelRunID]})
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	errs := make(chan error, len(refs))
	for _, ref := range refs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.Delete(ctx, ref); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	var failures []error
	for err := range errs {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}
func mergeEnv(base, overrides []string) []string {
	values := make(map[string]string, len(base)+len(overrides))
	for _, entry := range append(slices.Clone(base), overrides...) {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+values[key])
	}
	return out
}

type tailBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if n >= nativeLogLimit {
		b.data = append(b.data[:0], p[n-nativeLogLimit:]...)
		return n, nil
	}
	if excess := len(b.data) + n - nativeLogLimit; excess > 0 {
		copy(b.data, b.data[excess:])
		b.data = b.data[:len(b.data)-excess]
	}
	b.data = append(b.data, p...)
	return n, nil
}
func (b *tailBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return string(b.data) }
