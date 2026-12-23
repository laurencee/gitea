// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/modules/private"
	"gitea.dev/modules/setting"
)

type receiveTransfer struct {
	body       io.Reader
	response   io.Writer
	uploaded   atomic.Bool
	cancel     context.CancelFunc
	stopClient func() bool
	done       chan struct{}
}

func runPipedReceive(client context.Context, cmd *gitcmd.Command, body io.Reader, response io.Writer) error {
	ctx, cancel := context.WithCancel(graceful.GetManager().HammerContext())
	defer cancel()
	transfer := newReceiveTransfer(client, cancel, body, response)
	defer transfer.close()
	return cmd.WithStdinCopy(transfer).WithStdoutCopy(transfer).RunWithStderr(ctx)
}

func newReceiveTransfer(client context.Context, cancel context.CancelFunc, body io.Reader, response io.Writer) *receiveTransfer {
	t := &receiveTransfer{
		body: body, response: response, cancel: cancel,
		done: make(chan struct{}),
	}
	t.stopClient = context.AfterFunc(client, func() {
		if t.uploaded.Load() {
			// Git writes status after updating refs but before notifying Gitea.
			const completionTimeout = 10 * time.Minute
			select {
			case <-t.done:
				return
			case <-time.After(completionTimeout):
			}
		}
		cancel()
	})
	return t
}

func (t *receiveTransfer) close() {
	t.stopClient()
	close(t.done)
}

func (t *receiveTransfer) Read(p []byte) (int, error) {
	n, err := t.body.Read(p)
	if err == io.EOF {
		t.uploaded.Store(true)
	} else if err != nil {
		t.cancel()
	}
	return n, err
}

func (t *receiveTransfer) Write(p []byte) (int, error) {
	n, err := t.response.Write(p)
	if (err != nil || n != len(p)) && t.uploaded.Load() {
		// Drain stdout so a disconnected client cannot break Git's pipe before post-receive.
		t.response = io.Discard
		return len(p), nil
	}
	return n, err
}

func (h *serviceHandler) receiveHookPipe(doer *user_model.User, handler http.Handler) func(context.Context, io.Reader, io.Writer) error {
	return func(ctx context.Context, r io.Reader, w io.Writer) error {
		return serveReceiveHooks(ctx, r, w, func(req *receiveHookRequest) receiveHookFunc {
			if !git.IsStandardReceiveHook(h.getStorageRepo(), req.name) {
				return nil
			}
			if req.name == "update" {
				// Only branches and tags reach this point. The update hook rejects pull refs.
				return func(context.Context) (string, bool) { return "", true }
			}

			opts, ok := req.options(doer)
			if !ok {
				return nil
			}
			return func(ctx context.Context) (string, bool) {
				return h.runReceiveHook(ctx, req, opts, handler)
			}
		})
	}
}

func (req *receiveHookRequest) options(doer *user_model.User) (private.HookOptions, bool) {
	opts := private.HookOptions{
		UserID:                          doer.ID,
		UserName:                        doer.Name,
		GitAlternativeObjectDirectories: req.env[private.GitAlternativeObjectDirectories],
		GitObjectDirectory:              req.env[private.GitObjectDirectory],
		GitQuarantinePath:               req.env[private.GitQuarantinePath],
		GitPushOptions:                  make(private.GitPushOptions),
	}
	if doer.ExtDoerData != nil {
		opts.UserExtDoerData = doer.ExtDoerData.EncodeToString()
	}
	if raw, ok := req.env[private.GitPushOptionCount]; ok {
		count, err := strconv.Atoi(raw)
		if err != nil || count < 0 || count > len(req.env) {
			return opts, false
		}
		for i := range count {
			option, present := req.env["GIT_PUSH_OPTION_"+strconv.Itoa(i)]
			if !present {
				return opts, false
			}
			if k, v, ok := strings.Cut(option, "="); ok {
				opts.GitPushOptions[k] = v
			}
		}
	}
	for _, ref := range req.refs {
		opts.OldCommitIDs = append(opts.OldCommitIDs, ref.oldID)
		opts.NewCommitIDs = append(opts.NewCommitIDs, ref.newID)
		opts.RefFullNames = append(opts.RefFullNames, ref.name)
	}
	return opts, true
}

func (h *serviceHandler) runReceiveHook(ctx context.Context, req *receiveHookRequest, opts private.HookOptions, handler http.Handler) (string, bool) {
	name := req.name
	var extra private.ResponseExtra
	var result *private.HookPostReceiveResult
	start := time.Now()
	switch name {
	case "pre-receive":
		extra = private.HookPreReceive(ctx, h.repo.OwnerName, h.repo.Name, opts)
	case "post-receive":
		var transport http.RoundTripper
		if req.pipe != nil && handler != nil && !git.DefaultFeatures().UsingGogit {
			transport = postReceiveTransport{handler, h.repo.ID, req.pipe}
		}
		result, extra = private.HookPostReceiveWithTransport(ctx, h.repo.OwnerName, h.repo.Name, opts, transport)
	default:
		return "", false
	}
	if extra.HasError() {
		log.Error("Hook %s: %v", name, extra.Error)
		if extra.UserMsg == "" {
			extra.UserMsg = "Internal Server Error (no specific error)"
		}
		return "\nerror:\nerror: " + extra.UserMsg + "\nerror:\n", false
	}

	var out strings.Builder
	if setting.Git.VerbosePush && time.Since(start) >= setting.Git.VerbosePushDelay {
		n := len(opts.RefFullNames)
		if name == "pre-receive" {
			fmt.Fprintf(&out, "%s Checking %d references\nChecked %d references in total\n", strings.Repeat("*", n), n, n)
		} else {
			fmt.Fprintf(&out, "%s Processing %d references\n", strings.Repeat(".", n), n)
		}
	}
	if result != nil {
		for _, res := range result.Results {
			if !res.Message {
				continue
			}
			if res.Create {
				fmt.Fprintf(&out, "\nCreate a new pull request for '%s':\n", res.Branch)
			} else {
				out.WriteString("\nVisit the existing pull request:\n")
			}
			fmt.Fprintf(&out, "  %s\n\n", res.URL)
		}
	}
	return out.String(), true
}
