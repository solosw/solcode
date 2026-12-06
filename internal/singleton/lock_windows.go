//go:build windows

package singleton

import (
	"context"
	"errors"
	"os"
)

func acquireStartupLock(context.Context, string) (*os.File, error) {
	return nil, errors.New("singleton backend Unix sockets are not supported on Windows")
}

func acquireBackendLock(string) (*os.File, error) {
	return nil, errors.New("singleton backend Unix sockets are not supported on Windows")
}
