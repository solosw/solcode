//go:build !windows

package agentsession

import (
	"golang.org/x/sys/unix"
	"os"
	"syscall"
)

func mailboxInode(info os.FileInfo) uint64 { return uint64(info.Sys().(*syscall.Stat_t).Ino) }

func lockFile(file *os.File) error { return unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB) }
