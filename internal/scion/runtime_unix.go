//go:build !windows

package scion

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// Finish all group signaling before Wait releases the leader's PID. Stop and
// timeout paths share this lock and cannot signal a reused PID after reaping.
func (p *nativeProcess) wait() error {
	observeErr := awaitNativeExit(p.pid)
	p.signalMu.Lock()
	cleanupErr := killNativeProcess(p.pid, true)
	p.signalsClosed = true
	p.cleanupErr = errors.Join(observeErr, cleanupErr)
	p.signalMu.Unlock()
	return errors.Join(p.cleanupErr, p.cmd.Wait())
}

func nativeExecutable(mode os.FileMode) bool { return mode.Perm()&0111 != 0 }
func configureNativeProcess(cmd *exec.Cmd)   { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
func killNativeProcess(pid int, force bool) error {
	if pid <= 0 {
		return nil
	}
	signal := syscall.SIGTERM
	if force {
		signal = syscall.SIGKILL
	}
	err := syscall.Kill(-pid, signal)
	if errors.Is(err, syscall.EPERM) && nativeGroupHasNoLiveMembers(pid) {
		return nil
	}
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("signal native process group %d: %w", pid, err)
	}
	return nil
}
