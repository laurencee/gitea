// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"os"
	"path/filepath"
	"testing"

	"gitea.dev/modules/git/gitcmd"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPacksOutsideMultiPackIndex(t *testing.T) {
	repoDir := t.TempDir()
	require.NoError(t, gitcmd.NewCommand("init", "--bare").AddDynamicArguments(repoDir).Run(t.Context()))
	outside := func() int {
		count, err := PacksOutsideMultiPackIndex(mockRepository(repoDir))
		require.NoError(t, err)
		return count
	}
	addPack := func(from string) {
		stdin := "commit refs/heads/main\ncommitter a <a@a> 0 +0000\ndata 0\n" + from
		require.NoError(t, gitcmd.NewCommand("fast-import").WithDir(repoDir).WithStdinBytes([]byte(stdin)).Run(t.Context()))
		require.NoError(t, gitcmd.NewCommand("repack", "-d").WithDir(repoDir).Run(t.Context()))
	}
	assert.Equal(t, 0, outside())

	addPack("")
	addPack("from refs/heads/main^0\n")
	addPack("from refs/heads/main^0\n")
	assert.Equal(t, 3, outside())

	require.NoError(t, RepackGeometric(t.Context(), mockRepository(repoDir)))
	assert.Equal(t, 0, outside())
	packs, err := filepath.Glob(filepath.Join(repoDir, "objects", "pack", "*.pack"))
	require.NoError(t, err)
	merged := len(packs)
	assert.Less(t, merged, 3)

	addPack("from refs/heads/main^0\n")
	assert.Equal(t, 1, outside())

	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "objects", "pack", "multi-pack-index"), []byte("bad"), 0o644))
	assert.Equal(t, merged+1, outside())
}
