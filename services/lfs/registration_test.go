// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package lfs

import (
	stdCtx "context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUploadRegistration(t *testing.T) {
	failure := errors.New("database write failed")
	scenarios := []string{
		"commit", "failed commit", "failed insert", "failed begin", "slow begin",
		"canceled request", "canceled during insert", "queue timeout",
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := stdCtx.Background()
				source := uploadSource{repoID: 1, userID: 2}
				start := make(chan struct{})
				commit := make(chan struct{})
				transactions := 0
				q := registrationQueue{
					active: make(map[uploadSource]*registrationBatch),
					transaction: func(ctx stdCtx.Context, write func(stdCtx.Context) error) error {
						transactions++
						if scenario == "slow begin" {
							time.Sleep(20 * time.Second)
							return failure
						}
						if scenario == "failed begin" {
							return failure
						}
						if err := write(ctx); err != nil {
							return err
						}
						<-commit
						if scenario == "failed commit" {
							return failure
						}
						return nil
					},
				}
				first := make(chan error, 1)
				go func() {
					first <- q.store(ctx, source, func(stdCtx.Context) error {
						<-start
						return nil
					})
				}()
				synctest.Wait()

				good := make(chan error, 1)
				other := make(chan error, 1)
				goodCalls := 0
				go func() {
					good <- q.store(ctx, source, func(stdCtx.Context) error {
						goodCalls++
						return nil
					})
				}()
				synctest.Wait()
				request, cancel := stdCtx.WithCancel(ctx)
				defer cancel()
				go func() {
					other <- q.store(request, source, func(stdCtx.Context) error {
						if scenario == "canceled during insert" {
							cancel()
							return nil
						}
						if scenario == "failed insert" {
							return failure
						}
						return request.Err()
					})
				}()
				synctest.Wait()
				if scenario == "canceled request" {
					cancel()
					synctest.Wait()
					require.Len(t, other, 1)
					require.ErrorIs(t, <-other, stdCtx.Canceled)
				}

				// Unrelated uploads must not wait on this repository or user.
				save := func(stdCtx.Context) error { return nil }
				require.NoError(t, q.store(ctx, uploadSource{repoID: 2, userID: 2}, save))
				require.NoError(t, q.store(ctx, uploadSource{repoID: 1, userID: 3}, save))
				require.Zero(t, goodCalls)
				if scenario == "queue timeout" {
					time.Sleep(5 * time.Second)
					require.Len(t, good, 1)
					require.Len(t, other, 1)
				}
				close(start)
				require.NoError(t, <-first)
				synctest.Wait()
				switch scenario {
				case "canceled request", "queue timeout":
					require.Zero(t, transactions)
				default:
					require.Equal(t, 1, transactions)
				}
				if scenario == "commit" || scenario == "failed commit" {
					require.Empty(t, good)
					require.Empty(t, other)
				}
				close(commit)
				switch scenario {
				case "commit", "failed begin", "queue timeout":
					require.NoError(t, <-good)
					require.NoError(t, <-other)
					require.Equal(t, 1, goodCalls)
				case "failed commit":
					require.ErrorIs(t, <-good, failure)
					require.ErrorIs(t, <-other, failure)
					require.Equal(t, 1, goodCalls)
				case "failed insert":
					require.NoError(t, <-good)
					require.ErrorIs(t, <-other, failure)
					require.Equal(t, 2, goodCalls)
				case "slow begin":
					require.ErrorIs(t, <-good, failure)
					require.ErrorIs(t, <-other, failure)
					require.Zero(t, goodCalls)
				case "canceled request":
					require.NoError(t, <-good)
					require.Equal(t, 1, goodCalls)
				case "canceled during insert":
					require.NoError(t, <-good)
					require.ErrorIs(t, <-other, stdCtx.Canceled)
					require.Equal(t, 2, goodCalls)
				}
				require.Empty(t, q.active)
			})
		})
	}
}
