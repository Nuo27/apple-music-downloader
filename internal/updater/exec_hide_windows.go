//go:build windows

package updater

import (
	"os/exec"
	"syscall"
)

// hideConsole keeps child processes from flashing a console window when the
// updater itself was started without one, e.g. via the webui.
func hideConsole(c *exec.Cmd) *exec.Cmd {
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000 /* CREATE_NO_WINDOW */, HideWindow: true}
	return c
}
