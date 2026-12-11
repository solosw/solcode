//go:build !windows && !darwin && !linux

package scion

func awaitNativeExit(int) error            { return ErrUnsupported }
func nativeGroupHasNoLiveMembers(int) bool { return false }
