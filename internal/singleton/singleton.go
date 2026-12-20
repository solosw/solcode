package singleton

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"sync"
	"time"
)

const protocolVersion = "SC01"
const acknowledgement = "OK01"
const stopRequest = "ST01"
const healthRequest = "HE01"
const memoryRequest = "ME01"
const heapRequest = "HP01"

var ErrBackendRunning = errors.New("singleton backend is already running")

func DefaultPath() (string, error) {
	if runtime.GOOS == "windows" {
		return "", errors.New("singleton backend Unix sockets are not supported on Windows")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".solcode", "solcode.sock"), nil
}

func Dial(ctx context.Context, path string, start func() error) (net.Conn, error) {
	if path == "" {
		return nil, errors.New("singleton socket path is empty")
	}
	conn, err := dialOnce(ctx, path)
	if err == nil || start == nil {
		return conn, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("create singleton directory: %w", err)
	}
	lock, err := acquireStartupLock(ctx, path+".lock")
	if err != nil {
		return nil, err
	}
	conn, err = dialOnce(ctx, path)
	if err == nil {
		_ = lock.Close()
		return conn, nil
	}
	if err := start(); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("start singleton backend: %w", err)
	}
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = lock.Close()
			return nil, ctx.Err()
		case <-ticker.C:
			conn, err = dialOnce(ctx, path)
			if err == nil {
				_ = lock.Close()
				return conn, nil
			}
		}
	}
}

func dialOnce(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := handshake(conn, protocolVersion); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// Serve starts auxiliary services only after acquiring the backend ownership lock.
// Each service returns cleanup that runs before the socket and lock are released.
func Serve(ctx context.Context, path string, idle time.Duration, handler func(context.Context, net.Conn), services ...func(context.Context) (func(), error)) error {
	return ServeWithActivity(ctx, path, idle, nil, handler, services...)
}

// ServeWithActivity keeps the socket alive while detached jobs still need the backend.
func ServeWithActivity(ctx context.Context, path string, idle time.Duration, busy func() bool, handler func(context.Context, net.Conn), services ...func(context.Context) (func(), error)) error {
	if runtime.GOOS == "windows" {
		return errors.New("singleton backend Unix sockets are not supported on Windows")
	}
	if handler == nil {
		return errors.New("singleton backend handler is nil")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	runLock, err := acquireBackendLock(path + ".run.lock")
	if err != nil {
		return err
	}
	defer runLock.Close()
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("singleton path exists and is not a Unix socket: %s", path)
		}
		probeCtx, cancelProbe := context.WithTimeout(ctx, 100*time.Millisecond)
		live := Status(probeCtx, path)
		cancelProbe()
		if live {
			return ErrBackendRunning
		}
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove stale singleton socket: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		_ = os.Remove(path)
		return err
	}
	defer func() {
		_ = listener.Close()
		_ = os.Remove(path)
	}()
	unixListener := listener.(*net.UnixListener)
	var active int
	var lastActivity = time.Now()
	var mu sync.Mutex
	serverCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := make(chan struct{})
	var stopOnce sync.Once
	stopServer := func() { stopOnce.Do(func() { close(stop); cancel(); _ = listener.Close() }) }
	go func() {
		select {
		case <-ctx.Done():
			stopServer()
		case <-stop:
		}
	}()
	for _, start := range services {
		cleanup, err := start(serverCtx)
		if err != nil {
			stopServer()
			return err
		}
		defer cleanup()
	}
	var connections sync.WaitGroup
	defer func() { stopServer(); connections.Wait() }()
	for {
		if idle > 0 {
			_ = unixListener.SetDeadline(time.Now().Add(200 * time.Millisecond))
		}
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			if ne, ok := acceptErr.(net.Error); ok && ne.Timeout() {
				mu.Lock()
				expired := active == 0 && time.Since(lastActivity) >= idle
				mu.Unlock()
				if expired && (busy == nil || !busy()) {
					stopServer()
					return nil
				}
				continue
			}
			select {
			case <-stop:
				return nil
			default:
				return acceptErr
			}
		}
		connections.Go(func() { serveConn(serverCtx, conn, handler, stopServer, &mu, &active, &lastActivity) })
	}
}

func serveConn(ctx context.Context, conn net.Conn, handler func(context.Context, net.Conn), stop func(), mu *sync.Mutex, active *int, lastActivity *time.Time) {
	defer conn.Close()
	closed := make(chan struct{})
	defer close(closed)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-closed:
		}
	}()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var request [4]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil {
		return
	}
	switch string(request[:]) {
	case heapRequest:
		if _, err := io.WriteString(conn, acknowledgement); err != nil {
			return
		}
		// Snapshot sampled allocations without forcing GC or exposing an HTTP listener.
		_ = pprof.WriteHeapProfile(conn)
	case memoryRequest:
		if _, err := io.WriteString(conn, acknowledgement); err != nil {
			return
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		_ = json.NewEncoder(conn).Encode(MemoryStats{
			PID: os.Getpid(), Goroutines: runtime.NumGoroutine(), Limit: debug.SetMemoryLimit(-1),
			Managed: m.Sys - m.HeapReleased, HeapAlloc: m.HeapAlloc, HeapInuse: m.HeapInuse, HeapIdle: m.HeapIdle, HeapReleased: m.HeapReleased, TotalAlloc: m.TotalAlloc, NumGC: m.NumGC, ForcedGC: m.NumForcedGC, LastGC: m.LastGC, GCCPUFraction: m.GCCPUFraction,
		})
	case healthRequest:
		_, _ = io.WriteString(conn, acknowledgement)
	case stopRequest:
		_, _ = io.WriteString(conn, acknowledgement)
		stop()
	case protocolVersion:
		if _, err := io.WriteString(conn, acknowledgement); err != nil {
			return
		}
		_ = conn.SetDeadline(time.Time{})
		mu.Lock()
		*active++
		mu.Unlock()
		defer func() { mu.Lock(); *active--; *lastActivity = time.Now(); mu.Unlock() }()
		handler(ctx, conn)
	}
}

func handshake(conn net.Conn, request string) error {
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, request); err != nil {
		return err
	}
	response := make([]byte, len(acknowledgement))
	if _, err := io.ReadFull(conn, response); err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Time{})
	if string(response) != acknowledgement {
		return errors.New("singleton backend protocol mismatch")
	}
	return nil
}

func Stop(ctx context.Context, path string) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer conn.Close()
	return handshake(conn, stopRequest)
}

// MemoryStats reports Go runtime accounting, which excludes non-Go mappings and differs from RSS.
type MemoryStats struct {
	PID           int     `json:"pid"`
	Goroutines    int     `json:"goroutines"`
	Limit         int64   `json:"limit_bytes"`
	Managed       uint64  `json:"managed_bytes"`
	HeapAlloc     uint64  `json:"heap_alloc_bytes"`
	HeapInuse     uint64  `json:"heap_inuse_bytes"`
	HeapIdle      uint64  `json:"heap_idle_bytes"`
	HeapReleased  uint64  `json:"heap_released_bytes"`
	TotalAlloc    uint64  `json:"total_alloc_bytes"`
	NumGC         uint32  `json:"num_gc"`
	ForcedGC      uint32  `json:"forced_gc"`
	LastGC        uint64  `json:"last_gc_unix_nano"`
	GCCPUFraction float64 `json:"gc_cpu_fraction"`
}

func Memory(ctx context.Context, path string) (MemoryStats, error) {
	var stats MemoryStats
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return stats, err
	}
	defer conn.Close()
	if err = handshake(conn, memoryRequest); err != nil {
		return stats, fmt.Errorf("backend memory request failed (check backend version): %w", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	_ = conn.SetReadDeadline(deadline)
	err = json.NewDecoder(conn).Decode(&stats)
	return stats, err
}

// HeapProfile reads a binary pprof snapshot over the existing local socket.
func HeapProfile(ctx context.Context, path string, dst io.Writer) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err = handshake(conn, heapRequest); err != nil {
		return fmt.Errorf("backend heap request failed (check backend version): %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	n, err := io.Copy(dst, conn)
	if err != nil {
		return err
	}
	if n == 0 {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func Status(ctx context.Context, path string) bool {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return false
	}
	defer conn.Close()
	return handshake(conn, healthRequest) == nil
}
