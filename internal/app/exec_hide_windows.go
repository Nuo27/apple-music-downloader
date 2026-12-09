//go:build windows

package app

import (
	"os/exec"
	"syscall"
)

// hideConsole keeps child processes (ffmpeg etc.) from flashing a console
// window when amdl itself was started without one, e.g. from the webui.
// 在已有 SysProcAttr 上合并而非整体覆盖,调用方先设置的旗标不会被抹掉。
func hideConsole(c *exec.Cmd) *exec.Cmd {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.CreationFlags |= 0x08000000 /* CREATE_NO_WINDOW */
	c.SysProcAttr.HideWindow = true
	return c
}
