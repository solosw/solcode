//go:build !windows

package singleton

import (
	"context"
	"os"
	"syscall"
	"time"
)

func acquireStartupLock(ctx context.Context, path string) (*os.File, error) {
	return acquireLock(ctx, path, true)
}

func acquireBackendLock(path string) (*os.File, error) {
	return acquireLock(context.Background(), path, false)
}

func acquireLock(ctx context.Context, path string, wait bool) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			_ = f.Close()
			return nil, err
		}
		if !wait {
			_ = f.Close()
			return nil, ErrBackendRunning
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}
