// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"sync"
	"time"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/modules/log"
	"gitea.dev/modules/timeutil"
)

type tokenVersion struct {
	id   int64
	salt string
}

type tokenUse struct {
	tokenVersion
	used, cutoff timeutil.TimeStamp
}

var tokenUsage struct {
	sync.Mutex
	queue   chan tokenUse
	pending map[tokenVersion]bool
}

// The CLI cancels the graceful manager's parent on SIGTERM. Wait for this
// worker separately before the web command returns.
func StartTokenUsageWriter() func() {
	const queueCapacity = 64
	queue := make(chan tokenUse, queueCapacity)
	done := make(chan struct{})
	tokenUsage.Lock()
	tokenUsage.queue = queue
	tokenUsage.pending = make(map[tokenVersion]bool)
	tokenUsage.Unlock()

	go func() {
		defer close(done)
		for use := range queue {
			use.write(context.Background())
			tokenUsage.Lock()
			delete(tokenUsage.pending, use.tokenVersion)
			tokenUsage.Unlock()
		}
	}()

	return func() {
		tokenUsage.Lock()
		tokenUsage.queue = nil
		close(queue)
		tokenUsage.Unlock()

		const drainTimeout = 5 * time.Second
		select {
		case <-done:
		case <-time.After(drainTimeout):
			log.Warn("Timed out waiting for access token timestamps during shutdown")
		}
	}
}

func recordTokenUse(ctx context.Context, token *auth_model.AccessToken) {
	now := timeutil.TimeStampNow()
	cutoff := now.AddDuration(-time.Minute)
	if token.UpdatedUnix > token.CreatedUnix && token.UpdatedUnix > cutoff {
		return
	}

	use := tokenUse{tokenVersion{token.ID, token.TokenSalt}, max(now, token.CreatedUnix+1), cutoff}
	if !use.enqueue() {
		// Preserve the synchronous update during overload or shutdown.
		use.write(ctx)
	}
}

func (use tokenUse) enqueue() bool {
	tokenUsage.Lock()
	defer tokenUsage.Unlock()
	if tokenUsage.pending[use.tokenVersion] {
		return true
	}
	select {
	case tokenUsage.queue <- use:
		tokenUsage.pending[use.tokenVersion] = true
		return true
	default:
		return false
	}
}

func (use tokenUse) write(ctx context.Context) {
	if err := auth_model.TouchAccessToken(ctx, use.id, use.salt, use.used, use.cutoff); err != nil {
		log.Error("TouchAccessToken: %v", err)
	}
}
