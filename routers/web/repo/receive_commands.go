// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"

	"gitea.dev/modules/git"
	repo_service "gitea.dev/services/repository"

	"github.com/go-git/go-git/v5/plumbing/format/pktline"
)

type postReceiveTransport struct {
	handler http.Handler
	repoID  int64
	pipe    *receiveCommands
}

// Keep the normal private route and authentication middleware. Only an
// in-process call can carry the live pipe through to the locked branch lookup.
func (t postReceiveTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if req.Method != http.MethodPost || req.Response != nil {
		return nil, errors.New("unexpected post-receive request")
	}

	ctx := repo_service.WithBranchSyncGit(req.Context(), t.repoID, func(repo *git.Repository) repo_service.BranchSyncGit {
		return pipeBranches{repo, t.pipe}
	})
	local := req.Clone(ctx)
	local.RequestURI = local.URL.RequestURI()
	local.Host = local.URL.Host
	local.URL.Scheme, local.URL.Host = "", ""
	local.RemoteAddr = "127.0.0.1:0"
	resp := httptest.NewRecorder()
	t.handler.ServeHTTP(resp, local)
	return resp.Result(), nil
}

// Keepalives must not interrupt a command before its last reply packet.
type receiveCommands struct {
	mu      sync.Mutex
	scanner *pktline.Scanner
	writer  *bufio.Writer
	err     error
}

func (p *receiveCommands) send(line string) error {
	if p.err == nil {
		p.err = pktline.NewEncoder(p.writer).EncodeString(line)
	}
	if p.err == nil {
		p.err = p.writer.Flush()
	}
	return p.err
}

func (p *receiveCommands) read() []byte {
	if p.err == nil && p.scanner.Scan() && len(p.scanner.Bytes()) > 0 {
		return p.scanner.Bytes()
	}
	if p.err == nil {
		p.err = errors.Join(io.ErrUnexpectedEOF, p.scanner.Err())
	}
	return nil
}

func (p *receiveCommands) run(command string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.send(command); err != nil {
		return err
	}
	switch string(p.read()) {
	case "done":
		return nil
	case "failed":
		return fmt.Errorf("receive-pack failed to run %s", command)
	default:
		if p.err == nil {
			p.err = errors.New("invalid receive-pack command reply")
		}
		return p.err
	}
}

func (p *receiveCommands) object(command string) (git.CatFileObject, error) {
	if err := p.send(command); err != nil {
		return git.CatFileObject{}, err
	}
	line := string(p.read())
	switch line {
	case "failed", "missing":
		return git.CatFileObject{}, nil
	}
	if p.err != nil {
		return git.CatFileObject{}, p.err
	}
	fields := strings.Split(line, " ")
	if len(fields) == 4 && fields[0] == "object" && git.IsStringValidObjectID(nil, fields[1]) {
		if size, err := strconv.ParseInt(fields[3], 10, 64); err == nil && size >= 0 {
			return git.CatFileObject{ID: fields[1], Type: fields[2], Size: size}, nil
		}
	}
	p.err = errors.New("invalid receive-pack object reply")
	return git.CatFileObject{}, p.err
}

func (p *receiveCommands) lookup(ref string, contents bool) (git.CatFileObject, []byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	obj, err := p.object("info " + ref)
	// Ask for contents by immutable ID only, after bounding what Git will buffer.
	const maxPipeCommit = 1024 * 1024
	if err != nil || !contents || obj.Type != "commit" || obj.Size > min(git.MaxGitObjectSize, maxPipeCommit) {
		return obj, nil, err
	}
	got, err := p.object("contents " + obj.ID)
	if err != nil || got.ID == "" {
		return obj, nil, err
	}
	if got != obj {
		p.err = errors.New("receive-pack object changed during lookup")
		return obj, nil, p.err
	}
	data := make([]byte, obj.Size)
	for offset := 0; offset < len(data); {
		packet := p.read()
		if p.err != nil {
			return obj, nil, p.err
		}
		if len(packet) > len(data)-offset {
			p.err = errors.New("oversized receive-pack content")
			return obj, nil, p.err
		}
		offset += copy(data[offset:], packet)
	}
	return obj, data, nil
}

type pipeBranches struct {
	*git.Repository
	pipe *receiveCommands
}

func (b pipeBranches) GetBranchCommitID(ctx context.Context, name string) (string, error) {
	if obj, _, err := b.pipe.lookup(git.BranchPrefix+name, false); err == nil && obj.ID != "" {
		return obj.ID, nil
	}
	return b.Repository.GetBranchCommitID(ctx, name)
}

func (b pipeBranches) GetCommit(ctx context.Context, ref string) (*git.Commit, error) {
	obj, data, err := b.pipe.lookup(ref, true)
	if err != nil || data == nil {
		return b.Repository.GetCommit(ctx, ref)
	}
	return git.CommitFromReader(git.MustIDFromString(obj.ID), bytes.NewReader(data))
}

func (b pipeBranches) SetDefaultBranch(_ context.Context, name string) error {
	return b.pipe.run("set-head " + git.BranchPrefix + name)
}
