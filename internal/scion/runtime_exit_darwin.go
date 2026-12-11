package scion

import (
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
)

// The child remains unreaped, reserving its PID while its process group is cleaned.
func awaitNativeExit(pid int) error {
	fd, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	change := unix.Kevent_t{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}
	events := make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(fd, []unix.Kevent_t{change}, events, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		// Registering an already exited, unreaped child can report ESRCH.
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		if err != nil {
			return err
		}
		if n > 0 {
			if events[0].Flags&unix.EV_ERROR != 0 {
				if events[0].Data == int64(unix.ESRCH) {
					return nil
				}
				return fmt.Errorf("observe native exit: %w", unix.Errno(events[0].Data))
			}
			return nil
		}
	}
}

func nativeGroupHasNoLiveMembers(pid int) bool {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pid)
	if err != nil {
		return false
	}
	for _, p := range processes {
		const zombie = 5           // Darwin SZOMB.
		const exiting = 0x00002000 // Darwin P_WEXIT.
		if p.Proc.P_stat != zombie && p.Proc.P_flag&exiting == 0 {
			return false
		}
	}
	return true
}
