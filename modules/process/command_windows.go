// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package process

import (
	"os/exec"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"
)

var hasConsole = sync.OnceValue(func() bool {
	_, err := windows.GetConsoleCP()
	return err == nil
})

// Without a console, as in a service, Windows would start a console host for every console program started.
// A detached child gets none, and Git starts its own children the same way.
func setSysProcAttribute(cmd *exec.Cmd) {
	if !hasConsole() {
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	}
}

// There is no graceful way to kill a process on Windows at the moment
func (c *Cmd) onCancel() error {
	if c.onCancelUserFunc != nil {
		if err := c.onCancelUserFunc(); err != nil {
			return err
		}
	}
	return c.Process.Kill()
}
