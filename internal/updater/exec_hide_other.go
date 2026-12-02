//go:build !windows

package updater

import "os/exec"

func hideConsole(c *exec.Cmd) *exec.Cmd { return c }
