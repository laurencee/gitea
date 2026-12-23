// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"bufio"
	"context"
	"io"
	"slices"
	"strings"
	"time"

	"gitea.dev/modules/git"

	"github.com/go-git/go-git/v5/plumbing/format/pktline"
)

type receiveHookRequest struct {
	name     string
	env      map[string]string
	refs     []receiveHookRef
	reply    string
	commands bool
	pipe     *receiveCommands
}

type receiveHookRef struct {
	oldID, newID string
	name         git.RefName
}

func readReceiveHook(s *pktline.Scanner) (*receiveHookRequest, error) {
	const (
		maxRefs  = 500 // One batch in cmd/hook.go.
		maxBytes = 1024 * 1024
	)
	if !s.Scan() {
		return nil, s.Err()
	}
	if len(s.Bytes()) == 0 {
		return &receiveHookRequest{reply: "error"}, nil
	}
	name, ok := strings.CutPrefix(string(s.Bytes()), "hook ")
	req := &receiveHookRequest{name: name, env: make(map[string]string)}
	if !ok || (name != "pre-receive" && name != "update" && name != "post-receive") {
		req.reply = "error"
	}
	remaining := maxBytes
	for s.Scan() {
		if len(s.Bytes()) == 0 {
			if req.reply == "" && (len(req.refs) == 0 || name == "update" && len(req.refs) != 1) {
				req.reply = "error"
			}
			return req, nil
		}
		// Git finishes writing the whole request before reading a reply.
		if req.reply == "error" {
			continue
		}
		key, value, found := strings.Cut(string(s.Bytes()), " ")
		if req.commands {
			req.reply = "error"
			continue
		}
		if key == "commands" && name == "post-receive" && slices.Contains(strings.Fields(value), "set-head") {
			req.commands = true
			continue
		}
		if !found || (key != "env" && key != "ref") || strings.IndexByte(value, 0) >= 0 {
			req.reply = "error"
			continue
		}
		remaining -= len(s.Bytes())
		if remaining < 0 {
			req.reply = "fallback"
			continue
		}

		switch key {
		case "env":
			k, v, set := strings.Cut(value, "=")
			if _, exists := req.env[k]; name == "update" || !set || k == "" || exists {
				req.reply = "error"
				continue
			}
			req.env[k] = v
		case "ref":
			oldID, rest, _ := strings.Cut(value, " ")
			newID, ref, _ := strings.Cut(rest, " ")
			if len(oldID) != len(newID) || !git.IsStringValidObjectID(nil, oldID) || !git.IsStringValidObjectID(nil, newID) ||
				ref == "" || strings.ContainsAny(ref, " \t\r\n\x00") {
				req.reply = "error"
				continue
			}
			refName := git.RefName(ref)
			if len(req.refs) >= maxRefs || (!refName.IsBranch() && !refName.IsTag()) {
				req.reply = "fallback"
				continue
			}
			req.refs = append(req.refs, receiveHookRef{oldID, newID, refName})
		}
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	return nil, io.ErrUnexpectedEOF
}

type receiveHookFunc func(context.Context) (message string, accepted bool)

func serveReceiveHooks(ctx context.Context, r io.Reader, w io.Writer, prepare func(*receiveHookRequest) receiveHookFunc) error {
	s := pktline.NewScanner(bufio.NewReader(r))
	buf := bufio.NewWriter(w)
	enc := pktline.NewEncoder(buf)
	pipe := &receiveCommands{scanner: s, writer: buf}
	for {
		req, err := readReceiveHook(s)
		if err != nil || req == nil {
			return err
		}
		status := req.reply
		var run receiveHookFunc
		if status == "" {
			if req.commands {
				req.pipe = pipe
			}
			run = prepare(req)
			status = "fallback"
		}

		if run != nil {
			message, accepted, err := runReceiveHook(ctx, run, pipe)
			if err != nil {
				return err
			}
			status = "error"
			if accepted {
				status = "ok"
			}
			const prefix = "message "
			for len(message) > 0 {
				n := min(len(message), pktline.MaxPayloadSize-len(prefix))
				if err := enc.EncodeString(prefix + message[:n]); err != nil {
					return err
				}
				message = message[n:]
			}
		}
		if err := enc.EncodeString(status, pktline.FlushString); err != nil {
			return err
		}
		if err := buf.Flush(); err != nil {
			return err
		}
	}
}

func runReceiveHook(ctx context.Context, run receiveHookFunc, pipe *receiveCommands) (message string, accepted bool, err error) {
	// receive.keepAlive is in whole seconds. Git ignores the packet when disabled.
	const interval = time.Second
	done := make(chan struct{})
	stopped := make(chan error)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				stopped <- pipe.err
				return
			case <-ticker.C:
				pipe.mu.Lock()
				err := pipe.send("keepalive")
				pipe.mu.Unlock()
				if err != nil {
					stopped <- err
					return
				}
			}
		}
	}()
	defer func() {
		close(done)
		err = <-stopped
	}()
	message, accepted = run(ctx)
	return message, accepted, nil
}
