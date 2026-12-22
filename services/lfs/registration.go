// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package lfs

import (
	stdCtx "context"
	"errors"
	"os"
	"slices"
	"sync"
	"time"

	"gitea.dev/models/db"
	git_model "gitea.dev/models/git"
	lfs_module "gitea.dev/modules/lfs"
	"gitea.dev/modules/setting"
	"gitea.dev/services/context"
)

type uploadSource struct {
	repoID int64
	userID int64
}

type registrationQueue struct {
	mu          sync.Mutex
	active      map[uploadSource]*registrationBatch
	transaction func(stdCtx.Context, func(stdCtx.Context) error) error
}

type registration struct {
	ctx  stdCtx.Context
	save func(stdCtx.Context) error
}

type registrationBatch struct {
	done    chan struct{}
	waiting []*registration
	next    *registrationBatch
	retry   bool
	err     error
}

var (
	registrations          = registrationQueue{active: make(map[uploadSource]*registrationBatch), transaction: db.WithTx}
	errRegistrationAborted = errors.New("LFS registration aborted")
)

func registerUpload(ctx *context.Context, repoID int64, pointer lfs_module.Pointer) error {
	save := func(tx stdCtx.Context) error {
		_, err := git_model.NewLFSMetaObject(tx, repoID, pointer)
		return err
	}
	if !setting.Database.Type.IsSQLite3() || os.Getenv("GITEA_LFS_BATCH") != "1" || ctx.Doer == nil {
		return save(ctx)
	}
	return registrations.store(ctx, uploadSource{repoID, ctx.Doer.ID}, save)
}

func (q *registrationQueue) start(source uploadSource) *registrationBatch {
	batch := &registrationBatch{done: make(chan struct{}), err: errRegistrationAborted}
	q.active[source] = batch
	return batch
}

// Hand off only to requests already waiting for SQLite's writer.
func (q *registrationQueue) finish(source uploadSource, batch *registrationBatch) {
	q.mu.Lock()
	if len(batch.waiting) == 0 {
		delete(q.active, source)
	} else {
		batch.next = q.start(source)
	}
	close(batch.done)
	q.mu.Unlock()
}

func (q *registrationQueue) store(ctx stdCtx.Context, source uploadSource, save func(stdCtx.Context) error) error {
	const maxBatch = 16
	// An upload that waits longer registers by itself.
	const maxExtraWait = 2 * time.Second
	if err := ctx.Err(); err != nil {
		return err
	}
	q.mu.Lock()
	previous := q.active[source]
	if previous == nil {
		batch := q.start(source)
		q.mu.Unlock()
		defer q.finish(source, batch)
		return save(ctx)
	}
	if len(previous.waiting) == maxBatch {
		q.mu.Unlock()
		return save(ctx)
	}
	entry := &registration{ctx: ctx, save: save}
	previous.waiting = append(previous.waiting, entry)
	q.mu.Unlock()

	start := time.Now()
	select {
	case <-previous.done:
	case <-ctx.Done():
	case <-time.After(maxExtraWait):
	}

	q.mu.Lock()
	batch := previous.next
	if batch == nil {
		i := slices.Index(previous.waiting, entry)
		previous.waiting = slices.Delete(previous.waiting, i, i+1)
		q.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		return save(ctx)
	}
	q.mu.Unlock()

	if previous.waiting[0] == entry {
		q.commit(source, batch, previous.waiting)
	} else {
		<-batch.done
	}
	if batch.retry && time.Since(start) < maxExtraWait {
		if err := ctx.Err(); err != nil {
			return err
		}
		return save(ctx)
	}
	return batch.err
}

func (q *registrationQueue) commit(source uploadSource, batch *registrationBatch, writes []*registration) {
	defer q.finish(source, batch)
	first := writes[0]
	if len(writes) == 1 {
		batch.err = first.ctx.Err()
		if batch.err == nil {
			batch.err = first.save(first.ctx)
		}
		return
	}

	readyToCommit := false
	batch.err = q.transaction(first.ctx, func(tx stdCtx.Context) error {
		for _, write := range writes {
			if err := write.ctx.Err(); err != nil {
				return err
			}
			if err := write.save(tx); err != nil {
				return err
			}
		}
		for _, write := range writes {
			if err := write.ctx.Err(); err != nil {
				return err
			}
		}
		readyToCommit = true
		return nil
	})
	// A failed begin or rolled-back write can be retried individually. A
	// failed commit may have taken effect and must be reported to every caller.
	batch.retry = batch.err != nil && !readyToCommit
}
