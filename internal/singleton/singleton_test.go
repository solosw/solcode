package singleton

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

func TestServeKeepsPendingEventsAlive(t *testing.T) {
	path := testSocketPath(t)
	var pending atomic.Bool
	pending.Store(true)
	done := make(chan error, 1)
	checked := make(chan struct{}, 1)
	go func() {
		done <- ServeWithActivity(t.Context(), path, 10*time.Millisecond, func() bool {
			active := pending.Load()
			select {
			case checked <- struct{}{}:
			default:
			}
			return active
		}, func(context.Context, net.Conn) {})
	}()
	select {
	case <-checked:
	case <-time.After(3 * time.Second):
		t.Fatal("missing idle check")
	}
	if !Status(t.Context(), path) {
		t.Fatal("exited with a timer")
	}
	pending.Store(false)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("did not exit after final event")
	}
}

func TestServeDialMultipleClientsAndStop(t *testing.T) {
	path := testSocketPath(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var handled atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, path, 0, func(_ context.Context, conn net.Conn) { handled.Add(1); _, _ = io.Copy(io.Discard, conn) })
	}()
	waitSocket(t, path)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := Dial(context.Background(), path, nil)
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		}()
	}
	wg.Wait()
	deadline, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	var profile bytes.Buffer
	if err := HeapProfile(t.Context(), path, &profile); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(&profile)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, gz); err != nil || n == 0 {
		t.Fatalf("invalid profile %d %v", n, err)
	}
	gz.Close()
	stats, err := Memory(deadline, path)
	if err != nil || stats.PID != os.Getpid() || stats.Managed < stats.HeapAlloc || stats.HeapAlloc == 0 || stats.Goroutines < 1 || stats.Limit <= 0 {
		t.Fatalf("memory: %+v %v", stats, err)
	}
	if !Status(deadline, path) {
		t.Fatal("expected server status")
	}
	if err := Stop(deadline, path); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("server did not stop")
	}
	if handled.Load() != 4 {
		t.Fatalf("handled=%d, want 4", handled.Load())
	}
}

func TestDialStartsAtMostOneBackend(t *testing.T) {
	path := testSocketPath(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var starts atomic.Int32
	serverDone := make(chan error, 1)
	start := func() error {
		if starts.Add(1) == 1 {
			go func() {
				serverDone <- Serve(context.Background(), path, 0, func(_ context.Context, c net.Conn) { _, _ = io.Copy(io.Discard, c) })
			}()
		}
		return nil
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := Dial(ctx, path, start)
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		}()
	}
	wg.Wait()
	if starts.Load() != 1 {
		t.Fatalf("start called %d times, want 1", starts.Load())
	}
	_ = Stop(ctx, path)
	select {
	case <-serverDone:
	case <-time.After(time.Second):
		t.Fatal("server still running")
	}
}

func TestServeIdleTimeoutAndStaleSocket(t *testing.T) {
	path := testSocketPath(t)
	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- Serve(context.Background(), path, 80*time.Millisecond, func(context.Context, net.Conn) {})
	}()
	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("stale socket was not recovered")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("socket remains after stale recovery: %v", err)
	}
	serverDone = make(chan error, 1)
	go func() {
		serverDone <- Serve(context.Background(), path, 80*time.Millisecond, func(context.Context, net.Conn) {})
	}()
	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("idle server did not exit")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("socket remains: %v", err)
	}
}

func TestServeRejectsLiveBackend(t *testing.T) {
	path := testSocketPath(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, path, 0, func(_ context.Context, conn net.Conn) { _, _ = io.Copy(io.Discard, conn) })
	}()
	waitSocket(t, path)
	if err := Serve(context.Background(), path, 0, func(context.Context, net.Conn) {}); err != ErrBackendRunning {
		t.Fatalf("second backend error = %v, want %v", err, ErrBackendRunning)
	}
	if err := Stop(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("backend did not stop")
	}
}

func TestServeServiceLifecycleAndOwnership(t *testing.T) {
	path := testSocketPath(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready, closed := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, path, 0, func(context.Context, net.Conn) {}, func(ctx context.Context) (func(), error) {
			close(ready)
			return func() {
				if ctx.Err() == nil {
					t.Error("service context remains live on backend stop")
				}
				close(closed)
			}, nil
		})
	}()
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("service did not start")
	}
	err := Serve(ctx, path, 0, func(context.Context, net.Conn) {}, func(context.Context) (func(), error) {
		t.Error("a second backend started its service without owning the lock")
		return func() {}, nil
	})
	if err != ErrBackendRunning {
		t.Fatalf("second backend = %v", err)
	}
	if err := Stop(ctx, path); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("backend did not stop")
	}
	select {
	case <-closed:
	default:
		t.Fatal("service cleanup was not called")
	}
}

func waitSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("socket did not appear")
}
