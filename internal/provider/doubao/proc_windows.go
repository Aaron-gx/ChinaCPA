//go:build windows

package doubao

import (
	"os/exec"
	"syscall"
)

func hideBrowserWindow(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}
