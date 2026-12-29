//go:build !windows

package media

import "os/exec"

func setLowPriority(_ *exec.Cmd) {}
