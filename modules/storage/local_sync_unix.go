// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package storage

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func createUploadFile(dir string) (*os.File, error) {
	return os.CreateTemp(dir, "upload-*")
}

// syncRenamed makes the name of a renamed file survive a power loss: its folder holds the name,
// and the folders up to root may be new.
func syncRenamed(_ *os.File, root, path string) error {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		d, err := os.Open(dir)
		if err != nil {
			return err
		}
		err = d.Sync()
		d.Close()
		if errors.Is(err, syscall.EINVAL) {
			err = nil // some network and FUSE file systems cannot flush a folder
		}
		if err != nil || dir == root || len(dir) <= len(root) {
			return err
		}
	}
}
