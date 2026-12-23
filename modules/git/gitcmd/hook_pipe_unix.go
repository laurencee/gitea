// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package gitcmd

import (
	"fmt"
	"os"
	"os/exec"
)

func inheritHookPipe(cmd *exec.Cmd, in, out *os.File) (string, error) {
	const firstExtraFD = 3
	fd := firstExtraFD + len(cmd.ExtraFiles)
	cmd.ExtraFiles = append(cmd.ExtraFiles, in, out)
	return fmt.Sprintf("%d,%d", fd, fd+1), nil
}
