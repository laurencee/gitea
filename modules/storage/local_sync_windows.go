// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package storage

import "os"

// syncRenamed makes the name of a renamed file survive a power loss. Windows cannot flush a folder;
// flushing the file writes the volume's log, which holds the rename and any new folders.
func syncRenamed(_, path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
