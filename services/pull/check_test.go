// Copyright 2019 The Gitea Authors.
// All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPullRequest_AddToTaskQueue(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())

	idChan := make(chan int64, 10)
	testHandler := func(items ...string) []string {
		for _, s := range items {
			id, _ := strconv.ParseInt(s, 10, 64)
			idChan <- id
		}
		return nil
	}

	cfg, err := setting.GetQueueSettings(setting.CfgProvider, "pr_patch_checker")
	require.NoError(t, err)
	prPatchCheckerQueue, err = queue.NewWorkerPoolQueueWithContext(t.Context(), "pr_patch_checker", cfg, testHandler, true)
	require.NoError(t, err)

	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 2})
	AddToTaskQueue(db.DefaultContext, pr)

	assert.Eventually(t, func() bool {
		pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 2})
		return pr.Status == issues_model.PullRequestStatusChecking
	}, 1*time.Second, 100*time.Millisecond)

	has, err := prPatchCheckerQueue.Has(strconv.FormatInt(pr.ID, 10))
	assert.True(t, has)
	require.NoError(t, err)

	go prPatchCheckerQueue.Run()

	select {
	case id := <-idChan:
		assert.Equal(t, pr.ID, id)
	case <-time.After(time.Second):
		assert.FailNow(t, "Timeout: nothing was added to pullRequestQueue")
	}

	has, err = prPatchCheckerQueue.Has(strconv.FormatInt(pr.ID, 10))
	assert.False(t, has)
	require.NoError(t, err)

	pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 2})
	assert.Equal(t, issues_model.PullRequestStatusChecking, pr.Status)

	prPatchCheckerQueue.ShutdownWait(5 * time.Second)
	prPatchCheckerQueue = nil
}

func TestIsMergeSigningRequired(t *testing.T) {
	testCases := []struct {
		name       string
		mergeStyle repo_model.MergeStyle
		expected   bool
	}{
		{
			name:       "fast-forward never requires signing",
			mergeStyle: repo_model.MergeStyleFastForwardOnly,
			expected:   false,
		},
		{
			name:       "rebase requires signing even when up to date",
			mergeStyle: repo_model.MergeStyleRebase,
			expected:   true,
		},
		{
			name:       "rebase-merge requires signing",
			mergeStyle: repo_model.MergeStyleRebaseMerge,
			expected:   true,
		},
		{
			name:       "squash commits require signing",
			mergeStyle: repo_model.MergeStyleSquash,
			expected:   true,
		},
		{
			name:       "merge commits require signing",
			mergeStyle: repo_model.MergeStyleMerge,
			expected:   true,
		},
		{
			name:       "rebase-update style still requires signing",
			mergeStyle: repo_model.MergeStyleRebaseUpdate,
			expected:   true,
		},
		{
			name:       "empty merge style requires signing",
			mergeStyle: "",
			expected:   true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			assert.Equal(t, testCase.expected, isMergeSigningRequired(testCase.mergeStyle))
		})
	}
}

// failOnceLocker fails its first Lock, as a Redis that is briefly unreachable would.
type failOnceLocker struct {
	globallock.Locker
	failed atomic.Bool
}

func (l *failOnceLocker) Lock(ctx context.Context, key string) (context.Context, globallock.ReleaseFunc, error) {
	if l.failed.CompareAndSwap(false, true) {
		return ctx, func() {}, errors.New("redis unreachable")
	}
	return l.Locker.Lock(ctx, key)
}

// A conflict check whose lock fails is queued again, not dropped: the PR doesn't stay "checking".
func TestPullRequestCheckRetriedAfterLockFailure(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	locker := &failOnceLocker{Locker: globallock.NewMemoryLocker()}
	var l globallock.Locker = locker
	globallock.Override.Store(&l)
	defer globallock.Override.Store(nil)

	cfg, err := setting.GetQueueSettings(setting.CfgProvider, "pr_patch_checker")
	require.NoError(t, err)
	prPatchCheckerQueue, err = queue.NewWorkerPoolQueueWithContext(t.Context(), "pr_patch_checker", cfg, handler, true)
	require.NoError(t, err)
	defer func() {
		prPatchCheckerQueue.ShutdownWait(5 * time.Second)
		prPatchCheckerQueue = nil
	}()

	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 2})
	AddToTaskQueue(db.DefaultContext, pr)
	go prPatchCheckerQueue.Run()

	require.Eventually(t, func() bool {
		pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 2})
		return pr.Status != issues_model.PullRequestStatusChecking
	}, 30*time.Second, 100*time.Millisecond)
	assert.True(t, locker.failed.Load(), "the first lock failed")
}
