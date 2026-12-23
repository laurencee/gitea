// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package storage

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// createUploadFile opens the file so that it can be renamed while open. Opening it again after the rename
// would wait for the antivirus scan of the new file.
func createUploadFile(dir string) (*os.File, error) {
	name := filepath.Join(dir, "upload-"+strconv.FormatUint(rand.Uint64(), 10))
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, err := syscall.CreateFile(namePtr, syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE, nil, syscall.CREATE_NEW, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(handle), name), nil
}

// syncRenamed makes the name of a renamed file survive a power loss. Windows cannot flush a folder;
// flushing the file writes the volume's log, which holds the rename and any new folders.
func syncRenamed(renamed *os.File, _, _ string) error {
	return renamed.Sync()
}
