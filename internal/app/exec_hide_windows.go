//go:build windows

package app

import (
	"os/exec"
	"syscall"
)

// hideConsole keeps child processes (ffmpeg etc.) from flashing a console
// window when amdl itself was started without one, e.g. from the webui.
func hideConsole(c *exec.Cmd) *exec.Cmd {
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000 /* CREATE_NO_WINDOW */, HideWindow: true}
	return c
}
