//go:build unix

package trigger

import (
	"os"
	"os/exec"
	"syscall"
)

const scriptOpenFlags = syscall.O_NONBLOCK | syscall.O_NOFOLLOW

func configureCheck(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
}
