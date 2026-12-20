//go:build windows

package agentsession

import (
	"golang.org/x/sys/windows"
	"os"
)

// Windows FileInfo.Sys exposes timestamps and sizes, but no file index.
func mailboxInode(os.FileInfo) uint64 { return 0 }

func lockFile(file *os.File) error {
	var overlapped windows.Overlapped
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped)
}
