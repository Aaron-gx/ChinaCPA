//go:build !windows

package doubao

import "os/exec"

func hideBrowserWindow(_ *exec.Cmd) {}
