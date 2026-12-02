//go:build !windows

package app

import "os/exec"

func hideConsole(c *exec.Cmd) *exec.Cmd { return c }
