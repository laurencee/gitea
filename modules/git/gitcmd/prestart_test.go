// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package gitcmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const prestartTestGitEnv = "GITCMD_TEST_REAL_GIT"

// The test binary stands in for a Git with the prestart mode: it takes the request, then becomes the real Git.
func init() {
	realGit := os.Getenv(prestartTestGitEnv)
	if realGit == "" {
		return
	}
	args, env := os.Args[1:], os.Environ()
	if len(args) == 1 && args[0] == prestartArgument {
		header := make([]byte, len(prestartMagic)+4)
		if n, _ := io.ReadFull(os.Stdin, header); n == 0 {
			os.Exit(0)
		}
		body := make([]byte, binary.LittleEndian.Uint32(header[len(prestartMagic):]))
		if _, err := io.ReadFull(os.Stdin, body); err != nil || string(header[:len(prestartMagic)]) != prestartMagic {
			os.Exit(128)
		}
		next := func() string {
			n := binary.LittleEndian.Uint32(body)
			s := string(body[4 : 4+n])
			body = body[4+n:]
			return s
		}
		list := func() []string {
			n := binary.LittleEndian.Uint32(body)
			body = body[4:]
			items := make([]string, n)
			for i := range items {
				items[i] = next()
			}
			return items
		}
		if err := os.Chdir(next()); err != nil {
			os.Exit(128)
		}
		env, args = list(), list()
	}
	if len(args) == 1 && args[0] == "test-hook-pipe" {
		var in, out int
		for _, entry := range env {
			if handles, ok := strings.CutPrefix(entry, "GIT_RECEIVE_HOOK_PIPE="); ok {
				first, second, _ := strings.Cut(handles, ",")
				in, _ = strconv.Atoi(first)
				out, _ = strconv.Atoi(second)
			}
		}
		_, _ = os.NewFile(uintptr(out), "out").WriteString("ping\n")
		reply, _ := bufio.NewReader(os.NewFile(uintptr(in), "in")).ReadString('\n')
		fmt.Print(reply)
		os.Exit(0)
	}
	panic(syscall.Exec(realGit, append([]string{realGit}, args...), env))
}

func TestPrestartedCommands(t *testing.T) {
	if !filepath.IsAbs(GitExecutable) {
		require.NoError(t, SetExecutablePath(""))
	}
	realGit := GitExecutable
	testBinary, err := os.Executable()
	require.NoError(t, err)
	t.Setenv(prestartTestGitEnv, realGit)
	GitExecutable = testBinary
	defer func() { GitExecutable = realGit }()

	ctx, stopPool := context.WithCancel(t.Context())
	defer stopPool()
	StartPrestartPool(ctx, 2)
	pool := activePrestartPool.Load()
	require.NotNil(t, pool)
	ready := func() {
		require.Eventually(t, func() bool { return len(pool.idle) == cap(pool.idle) }, 5*time.Second, time.Millisecond)
	}

	repoDir := t.TempDir()
	require.NoError(t, NewCommand("init", "--bare").AddDynamicArguments(repoDir).Run(t.Context()))
	run := func(cmd *Command) (stdout, stderr string, usedPool bool, err error) {
		out, errOut, runErr := cmd.RunStdString(t.Context())
		return out, errOut, cmd.prestarted != nil, runErr
	}

	ready()
	stdout, _, usedPool, err := run(NewCommand("rev-parse", "--absolute-git-dir").WithDir(repoDir))
	require.NoError(t, err)
	assert.True(t, usedPool)
	assert.Equal(t, repoDir, strings.TrimSpace(stdout))

	ready()
	stdout, _, usedPool, err = run(NewCommand("hash-object", "--stdin").WithDir(repoDir).WithStdinBytes([]byte("content")))
	require.NoError(t, err)
	assert.True(t, usedPool)
	assert.Equal(t, "6b584e8ece562ebffc15d38808cd6b98fc3d97ea\n", stdout)

	ready()
	_, stderr, usedPool, err := run(NewCommand("ls-tree", "no-such").WithDir(repoDir))
	assert.True(t, usedPool)
	require.Error(t, err)
	assert.Equal(t, "fatal: not a valid object name no-such\n", strings.ToLower(stderr))
	assert.True(t, IsErrorExitCode(err, 128))

	ready()
	reply := &bytes.Buffer{}
	hook := NewCommand("test-hook-pipe").WithStdoutBuffer(reply).WithReceiveHookPipe(func(_ context.Context, r io.Reader, w io.Writer) error {
		line, err := bufio.NewReader(r).ReadString('\n')
		if err != nil {
			return err
		}
		_, err = io.WriteString(w, strings.Replace(line, "ping", "pong", 1))
		return err
	})
	require.NoError(t, hook.Run(t.Context()))
	assert.NotNil(t, hook.prestarted)
	assert.Equal(t, "pong\n", reply.String())

	ready()
	blocked, unblock := io.Pipe()
	defer unblock.Close()
	cancelCtx, cancel := context.WithCancel(t.Context())
	waiting := NewCommand("hash-object", "--stdin").WithDir(repoDir).WithStdinCopy(blocked)
	require.NoError(t, waiting.Start(cancelCtx))
	assert.NotNil(t, waiting.prestarted)
	cancel()
	unblock.Close()
	assert.Error(t, waiting.Wait())

	ready()
	_, _, usedPool, err = run(NewCommand("rev-parse", "--absolute-git-dir").WithDir(filepath.Join(repoDir, "missing")))
	assert.False(t, usedPool)
	assert.Error(t, err)

	stopPool()
	require.Eventually(t, func() bool { return activePrestartPool.Load() == nil }, 5*time.Second, time.Millisecond)
	stdout, _, usedPool, err = run(NewCommand("rev-parse", "--absolute-git-dir").WithDir(repoDir))
	require.NoError(t, err)
	assert.False(t, usedPool)
	assert.Equal(t, repoDir, strings.TrimSpace(stdout))
}
