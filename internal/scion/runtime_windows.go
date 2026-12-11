//go:build windows

package scion

import (
	"os"
	"os/exec"
	"strconv"
)

func (p *nativeProcess) wait() error {
	err := p.cmd.Wait()
	p.signalMu.Lock()
	p.signalsClosed = true
	p.signalMu.Unlock()
	return err
}

func nativeExecutable(mode os.FileMode) bool { return mode.IsRegular() }
func configureNativeProcess(cmd *exec.Cmd)   {}
func killNativeProcess(pid int, force bool) error {
	if pid <= 0 {
		return nil
	}
	return exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run()
}
