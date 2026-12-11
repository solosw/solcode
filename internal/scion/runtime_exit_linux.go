package scion

import (
	"errors"
	"golang.org/x/sys/unix"
)

func awaitNativeExit(pid int) error {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func nativeGroupHasNoLiveMembers(int) bool { return false }
