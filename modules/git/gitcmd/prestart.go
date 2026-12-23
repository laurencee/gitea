// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package gitcmd

import (
	"cmp"
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"gitea.dev/modules/log"
	"gitea.dev/modules/process"
)

// A Git that supports `git --prestart` loads, then waits on stdin for one request naming the
// directory, environment and arguments it should continue with. Starting it ahead of time takes
// process creation and Git's start-up out of the command that later uses it.
const (
	prestartArgument = "--prestart"
	prestartMagic    = "GPS1"
)

type prestarted struct {
	cmd      *process.Cmd
	cancel   context.CancelFunc
	stdin    *os.File
	stdout   *os.File
	stderr   *os.File
	requests *os.File
	replies  *os.File
	hookPipe string
	exited   chan struct{}
	waitErr  error
}

func newPrestarted(dir string) (_ *prestarted, err error) {
	var files []*os.File
	defer func() {
		if err != nil {
			for _, f := range files {
				f.Close()
			}
		}
	}()
	pipe := func() (r, w *os.File) {
		if err != nil {
			return nil, nil
		}
		if r, w, err = os.Pipe(); err == nil {
			files = append(files, r, w)
		}
		return r, w
	}
	stdinRead, stdin := pipe()
	stdout, stdoutWrite := pipe()
	stderr, stderrWrite := pipe()
	repliesRead, replies := pipe()
	requests, requestsWrite := pipe()
	if err != nil {
		return nil, err
	}

	// The command that takes this process over cancels it, not the context of the pool.
	ctx, cancel := context.WithCancel(context.Background())
	cmd := process.CommandContext(ctx, GitExecutable, prestartArgument)
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinRead, stdoutWrite, stderrWrite
	hookPipe, err := inheritHookPipe(cmd.Cmd, repliesRead, requestsWrite)
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	for _, f := range []*os.File{stdinRead, stdoutWrite, stderrWrite, repliesRead, requestsWrite} {
		f.Close()
	}

	p := &prestarted{
		cmd: cmd, cancel: cancel, hookPipe: hookPipe, exited: make(chan struct{}),
		stdin: stdin, stdout: stdout, stderr: stderr, requests: requests, replies: replies,
	}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.exited)
	}()
	return p, nil
}

func (p *prestarted) discard() {
	p.cancel()
	for _, f := range []*os.File{p.stdin, p.stdout, p.stderr, p.requests, p.replies} {
		f.Close()
	}
}

type prestartPool struct {
	idle chan *prestarted
}

var activePrestartPool atomic.Pointer[prestartPool]

// StartPrestartPool keeps size prestarted Git processes ready until ctx ends.
// Commands that cannot use one, or find none ready, start Git as usual.
func StartPrestartPool(ctx context.Context, size int) {
	if size <= 0 {
		return
	}
	probe := process.CommandContext(ctx, GitExecutable, prestartArgument)
	if output, err := probe.CombinedOutput(); err != nil || len(output) != 0 {
		log.Warn("Git at %s has no %s mode, PRESTART_POOL_SIZE is ignored", GitExecutable, prestartArgument)
		return
	}

	pool := &prestartPool{idle: make(chan *prestarted, size-1)} // run holds one more while it waits to add it
	activePrestartPool.Store(pool)
	log.Info("Keeping %d prestarted Git processes ready", size)
	go pool.run(ctx)
}

func (pool *prestartPool) run(ctx context.Context) {
	const retryDelay = 5 * time.Second
	defer func() {
		activePrestartPool.CompareAndSwap(pool, nil)
		for {
			select {
			case p := <-pool.idle:
				p.discard()
			default:
				return
			}
		}
	}()
	for ctx.Err() == nil {
		p, err := newPrestarted(HomeDir())
		if err != nil {
			log.Error("Unable to prestart git: %v", err)
			select {
			case <-ctx.Done():
			case <-time.After(retryDelay):
			}
			continue
		}
		select {
		case pool.idle <- p:
		case <-ctx.Done():
			p.discard()
		}
	}
}

func takePrestarted() *prestarted {
	pool := activePrestartPool.Load()
	if pool == nil {
		return nil
	}
	for {
		select {
		case p := <-pool.idle:
			select {
			case <-p.exited:
				p.discard()
			default:
				return p
			}
		default:
			return nil
		}
	}
}

func prestartRequest(dir string, env, args []string) []byte {
	header := len(prestartMagic) + binary.Size(uint32(0))
	request := append([]byte(prestartMagic), 0, 0, 0, 0)
	putCount := func(n int) {
		request = binary.LittleEndian.AppendUint32(request, uint32(n))
	}
	putString := func(s string) {
		putCount(len(s))
		request = append(request, s...)
	}
	putString(dir)
	putCount(len(env))
	for _, entry := range env {
		putString(entry)
	}
	putCount(len(args))
	for _, arg := range args {
		putString(arg)
	}
	binary.LittleEndian.PutUint32(request[len(prestartMagic):], uint32(len(request)-header))
	return request
}

func isPrestartString(s string) bool {
	return utf8.ValidString(s) && strings.IndexByte(s, 0) < 0
}

func isFile(v any) bool {
	_, ok := v.(*os.File)
	return ok
}

// startPrestarted hands the command to a prestarted Git. It reports false, having changed nothing,
// when the command needs a normal start.
func (c *Command) startPrestarted() bool {
	if activePrestartPool.Load() == nil || c.cmdCtx.Err() != nil || c.prog != GitExecutable || c.pipelineFunc != nil ||
		isFile(c.cmdStdin) || isFile(c.cmdStdout) || isFile(c.cmdStderr) {
		return false
	}
	// The prestarted process has another working directory, so a relative one would name another folder there.
	dir, err := filepath.Abs(c.cmd.Dir)
	if err != nil {
		return false
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return false
	}
	env, args := c.cmd.Environ(), c.cmd.Args[1:]
	for _, list := range [][]string{{dir}, env, args} {
		if slices.ContainsFunc(list, func(s string) bool { return !isPrestartString(s) }) {
			return false
		}
	}

	p := takePrestarted()
	if p == nil {
		return false
	}
	if c.receiveHookPipe != nil {
		env = append(env, receiveHookPipeEnv(p.hookPipe)...)
	}
	stopCancel := context.AfterFunc(c.cmdCtx, p.cancel)
	if _, err := p.stdin.Write(prestartRequest(dir, env, args)); err != nil {
		stopCancel()
		p.discard()
		return false
	}

	c.cmd = p.cmd
	c.prestarted = p
	c.prestartStopCancel = stopCancel
	if c.cmdStdin == nil {
		p.stdin.Close()
	} else {
		c.prestartCopies.Go(func() error {
			_, err := io.Copy(p.stdin, c.cmdStdin)
			p.stdin.Close()
			if isBrokenPipe(err) {
				return nil // Git may exit without reading all of its input, as with os/exec
			}
			return err
		})
	}
	for _, output := range []struct {
		from *os.File
		to   io.Writer
	}{{p.stdout, c.cmdStdout}, {p.stderr, c.cmdStderr}} {
		to := output.to
		if to == nil {
			to = io.Discard
		}
		c.prestartCopies.Go(func() error {
			_, err := io.Copy(to, output.from)
			output.from.Close()
			return err
		})
	}
	if c.receiveHookPipe == nil {
		p.requests.Close()
		p.replies.Close()
	} else {
		c.pipelineFunc = func(ctx Context) error {
			defer p.requests.Close()
			defer p.replies.Close()
			return c.receiveHookPipe(ctx, p.requests, p.replies)
		}
	}
	return true
}

func (c *Command) waitProcess() error {
	p := c.prestarted
	if p == nil {
		return c.cmd.Wait()
	}
	<-p.exited
	c.prestartStopCancel()
	p.cancel()
	return cmp.Or(p.waitErr, c.prestartCopies.Wait())
}
