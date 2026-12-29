//go:build windows

package media

import (
	"os/exec"
	"syscall"
)

const belowNormalPriorityClass = 0x00004000

func setLowPriority(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= belowNormalPriorityClass
}
