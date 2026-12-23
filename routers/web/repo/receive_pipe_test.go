// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/private"

	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/stretchr/testify/require"
)

func TestReceiveHookPipe(t *testing.T) {
	var in, out bytes.Buffer
	enc := pktline.NewEncoder(&in)
	oldID := strings.Repeat("0", git.Sha1ObjectFormat.FullLength())
	newID := strings.Repeat("a", len(oldID))
	ref := "ref " + oldID + " " + newID + " "
	require.NoError(t, enc.EncodeString("hook pre-receive", "env GIT_PUSH_OPTION_COUNT=1",
		"env GIT_PUSH_OPTION_0=key=a=b", "env GITEA_PUSHER_ID=1", "env GIT_OBJECT_DIRECTORY=incoming",
		"env GIT_ALTERNATE_OBJECT_DIRECTORIES=existing", "env GIT_QUARANTINE_PATH=incoming",
		ref+"refs/heads/topic", ref+"refs/tags/one", pktline.FlushString))
	require.NoError(t, enc.EncodeString("hook update", ref+"refs/pull/1/head", pktline.FlushString))
	require.NoError(t, enc.EncodeString("hook post-receive", ref+"refs/heads/topic", pktline.FlushString))

	var calls []string
	err := serveReceiveHooks(t.Context(), &in, &out, func(req *receiveHookRequest) receiveHookFunc {
		opts, ok := req.options(&user_model.User{ID: 42, Name: "actor"})
		require.True(t, ok)
		require.Equal(t, int64(42), opts.UserID)
		require.Equal(t, "actor", opts.UserName)
		calls = append(calls, req.name)
		if req.name == "pre-receive" {
			require.Equal(t, []git.RefName{"refs/heads/topic", "refs/tags/one"}, opts.RefFullNames)
			require.Equal(t, []string{oldID, oldID}, opts.OldCommitIDs)
			require.Equal(t, []string{newID, newID}, opts.NewCommitIDs)
			require.Equal(t, private.GitPushOptions{"key": "a=b"}, opts.GitPushOptions)
			require.Equal(t, "incoming", opts.GitObjectDirectory)
			require.Equal(t, "existing", opts.GitAlternativeObjectDirectories)
			require.Equal(t, "incoming", opts.GitQuarantinePath)
			return func(context.Context) (string, bool) { return "denied", false }
		}
		require.Empty(t, opts.GitPushOptions)
		return func(context.Context) (string, bool) { return "", true }
	})
	require.NoError(t, err)
	require.Equal(t, []string{"pre-receive", "post-receive"}, calls)
	require.Equal(t, "0012message denied0009error0000000cfallback00000006ok0000", out.String())
}

func TestReceiveHookPipeInvalidRequest(t *testing.T) {
	id := strings.Repeat("a", git.Sha1ObjectFormat.FullLength())
	ref := "ref " + id + " " + id + " refs/heads/main"
	for _, packets := range [][]string{
		{pktline.FlushString},
		{"hook pre-receive"},
		{"hook pre-receive", "unknown policy", ref, pktline.FlushString},
		{"hook pre-receive", "env GIT_PUSH_OPTION_COUNT", ref, pktline.FlushString},
		{"hook pre-receive", "env A=1", "env A=2", ref, pktline.FlushString},
		{"hook update\x00", ref, pktline.FlushString},
		{"hook update", "env A=1", ref, pktline.FlushString},
		{"hook pre-receive", "hook update", pktline.FlushString},
		{"hook pre-receive", "ref invalid", pktline.FlushString},
		{"hook update", ref, "commands update-server-info set-head", pktline.FlushString},
		{"hook post-receive", ref, "commands update-server-info set-head", ref, pktline.FlushString},
		{"hook update", pktline.FlushString},
	} {
		var in, out bytes.Buffer
		require.NoError(t, pktline.NewEncoder(&in).EncodeString(packets...))
		err := serveReceiveHooks(t.Context(), &in, &out, func(*receiveHookRequest) receiveHookFunc {
			t.Fatal("malformed request reached hook")
			return nil
		})
		if packets[len(packets)-1] == pktline.FlushString {
			require.NoError(t, err)
			require.Equal(t, "0009error0000", out.String())
		} else {
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.Empty(t, out.String())
		}
	}
}

func TestReceiveHookCommands(t *testing.T) {
	id := strings.Repeat("a", git.Sha1ObjectFormat.FullLength())
	ref := "refs/heads/main"
	commit := "tree " + id + "\n\nmessage\n"
	header := fmt.Sprintf("object %s commit %d", id, len(commit))
	var in, out bytes.Buffer
	require.NoError(t, pktline.NewEncoder(&in).EncodeString(
		"hook post-receive", "ref "+id+" "+id+" "+ref, "commands update-server-info set-head later-command", pktline.FlushString,
		"done", header, header, header, commit[:10], commit[10:], "failed",
	))
	err := serveReceiveHooks(t.Context(), &in, &out, func(req *receiveHookRequest) receiveHookFunc {
		return func(ctx context.Context) (string, bool) {
			require.NoError(t, req.pipe.run("update-server-info"))
			branches := pipeBranches{pipe: req.pipe}
			got, err := branches.GetBranchCommitID(ctx, "main")
			require.NoError(t, err)
			require.Equal(t, id, got)
			c, err := branches.GetCommit(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, "message", c.MessageTitle())
			require.Error(t, branches.SetDefaultBranch(ctx, "main"))
			return "", true
		}
	})
	require.NoError(t, err)
	var want bytes.Buffer
	require.NoError(t, pktline.NewEncoder(&want).EncodeString("update-server-info", "info "+ref, "info "+ref, "contents "+id, "set-head "+ref, "ok", pktline.FlushString))
	require.Equal(t, want.String(), out.String())
}

func TestReceiveHookObjectReplies(t *testing.T) {
	id := strings.Repeat("a", git.Sha256ObjectFormat.FullLength())
	header := "object " + id + " commit "
	for _, tc := range []struct {
		replies []string
		wantErr bool
	}{
		{[]string{"missing"}, false},
		{[]string{"failed"}, false},
		{[]string{header + "2147483648"}, false},
		{[]string{header + "-1"}, true},
		{[]string{header + "2", header + "2", "x"}, true},
		{[]string{header + "2", header + "2", "xyz"}, true},
		{[]string{header + "2", header + "3"}, true},
	} {
		var in, out bytes.Buffer
		require.NoError(t, pktline.NewEncoder(&in).EncodeString(tc.replies...))
		p := &receiveCommands{scanner: pktline.NewScanner(&in), writer: bufio.NewWriter(&out)}
		_, data, err := p.lookup("refs/heads/main", true)
		require.Nil(t, data)
		if tc.wantErr {
			require.Error(t, err)
			before := out.String()
			require.Error(t, p.run("update-server-info"))
			require.Equal(t, before, out.String())
		} else {
			require.NoError(t, err)
			require.NotContains(t, out.String(), "contents")
		}
	}
}

func TestPostReceiveTransport(t *testing.T) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://localhost/api/internal/hook/post-receive/owner/repo", strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header.Set("Authorization", "token test")
	calls := 0
	transport := postReceiveTransport{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		require.Equal(t, req.Header.Get("Authorization"), r.Header.Get("Authorization"))
		require.Equal(t, req.URL.Path, r.RequestURI)
		require.False(t, r.URL.IsAbs())
		w.WriteHeader(http.StatusForbidden)
	})}
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.True(t, req.URL.IsAbs())
	req.Response = resp
	req.Body = nil
	redirect, err := transport.RoundTrip(req)
	if redirect != nil {
		redirect.Body.Close()
		t.Fatal("redirect reached the handler")
	}
	require.Error(t, err)
	require.Equal(t, 1, calls)
}

func TestReceiveTransferDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, disconnect := context.WithCancel(t.Context())
		command, cancel := context.WithCancel(t.Context())
		defer cancel()
		transfer := newReceiveTransfer(client, cancel, strings.NewReader("pack"), io.Discard)
		defer transfer.close()
		_, err := io.Copy(io.Discard, transfer)
		require.NoError(t, err)
		time.Sleep(time.Hour)
		require.NoError(t, command.Err())
		disconnect()
		synctest.Wait()
		require.NoError(t, command.Err())
		<-command.Done()
		require.ErrorIs(t, command.Err(), context.Canceled)
	})

	for _, complete := range []bool{false, true} {
		client, disconnect := context.WithCancel(t.Context())
		command, cancel := context.WithCancel(t.Context())
		reader, writer := io.Pipe()
		require.NoError(t, reader.Close())
		transfer := newReceiveTransfer(client, cancel, strings.NewReader("pack"), writer)
		if complete {
			_, err := io.Copy(io.Discard, transfer)
			require.NoError(t, err)
		}
		disconnect()
		n, err := transfer.Write([]byte("status"))
		if complete {
			require.NoError(t, err)
			require.Equal(t, len("status"), n)
			require.NoError(t, command.Err())
		} else {
			require.ErrorIs(t, err, io.ErrClosedPipe)
			<-command.Done()
			require.ErrorIs(t, command.Err(), context.Canceled)
		}
		transfer.close()
		cancel()
	}
}
