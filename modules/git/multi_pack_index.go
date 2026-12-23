// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/git/gitrepo"
)

// https://git-scm.com/docs/gitformat-pack#_multi_pack_index_midx_files_have_the_following_format
const (
	multiPackIndexSignature  = "MIDX"
	multiPackIndexCountStart = 8
	multiPackIndexCountEnd   = 12
)

// PacksOutsideMultiPackIndex counts the pack files that the repository's multi-pack-index does not cover.
func PacksOutsideMultiPackIndex(repo RepositoryFacade) (int, error) {
	packDir := filepath.Join(gitrepo.RepoLocalPath(repo), "objects", "pack")
	entries, err := os.ReadDir(packDir)
	if err != nil {
		return 0, err
	}
	packs := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".pack") {
			packs++
		}
	}

	index, err := os.Open(filepath.Join(packDir, "multi-pack-index"))
	if errors.Is(err, fs.ErrNotExist) {
		return packs, nil
	}
	if err != nil {
		return 0, err
	}
	defer index.Close()
	header := make([]byte, multiPackIndexCountEnd)
	if _, err := io.ReadFull(index, header); err != nil || !bytes.HasPrefix(header, []byte(multiPackIndexSignature)) {
		return packs, nil
	}

	indexed := int(binary.BigEndian.Uint32(header[multiPackIndexCountStart:]))
	return max(packs-indexed, 0), nil
}

// RepackGeometric merges the smaller packs and writes a multi-pack-index over all of them. A fetch slows with every pack, index or not.
func RepackGeometric(ctx context.Context, repo RepositoryFacade) error {
	return gitcmd.NewCommand("repack", "-d", "--geometric=2", "--write-midx").WithRepo(repo).RunWithStderr(ctx)
}
