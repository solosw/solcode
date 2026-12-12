//go:build !unix

package trigger

import "os/exec"

const scriptOpenFlags = 0

func configureCheck(cmd *exec.Cmd) {}
