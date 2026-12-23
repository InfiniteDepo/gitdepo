// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package secretscan

import (
	"context"
	"fmt"
	"testing"
	"time"

	"forgejo.org/modules/globallock"
	"forgejo.org/modules/globallock/globallocktest"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A repository that another holder scans is busy for a text item, and a scan or a waiting text item waits for it.
func TestRepoScanLockOtherHolder(t *testing.T) {
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			release := globallocktest.Hold(t, globallocktest.OtherHolder(t, backend), repoScanKey(9))
			_, _, err := (&textJob{}).lock(t.Context(), 9)
			require.ErrorIs(t, err, errTextBusy)

			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			_, _, err = (&textJob{wait: true}).lock(ctx, 9)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			_, unlock, err := lockRepoScan(ctx, 9)
			unlock()
			require.ErrorIs(t, err, context.DeadlineExceeded)

			release()
			held, unlock, err := (&textJob{}).lock(t.Context(), 9)
			require.NoError(t, err)
			require.NoError(t, held.Err())
			unlock()
			assert.Error(t, held.Err(), "the work under the lock runs on the held context, which ends with it")
		})
	}
}

// Without the lock service a scan doesn't run and doesn't queue itself again at once (that would spin): the handler
// hands the repository back, so the queue retries it after its delay.
func TestScanWithoutLockServiceIsRetried(t *testing.T) {
	repo := enable(t)
	var pushed []int64
	defer test.MockVariableValue(&scanQueue, &queue.WorkerPoolQueue[int64]{})()
	defer test.MockVariableValue(&pushQueue, func(id int64) error { pushed = append(pushed, id); return nil })()
	globallocktest.FailLocks(t)

	requeue, err := scan(t.Context(), repo.ID)
	require.ErrorIs(t, err, errScanLockUnavailable)
	assert.False(t, requeue)
	assert.Equal(t, []int64{repo.ID}, handler(repo.ID))
	assert.Empty(t, pushed, "not queued again at once")
}

// A text item whose lock is lost stores nothing: the work under the lock runs on the held context, which the loss
// cancels.
func TestTextWorkRunsOnHeldContext(t *testing.T) {
	repo := enableText(t)
	issue := newIssue(t, repo, "t", token("lost"))
	globallocktest.LoseLocks(t)
	held, unlock, err := (&textJob{}).lock(t.Context(), repo.ID)
	require.NoError(t, err)
	unlock()
	require.ErrorIs(t, context.Cause(held), globallock.ErrLockLost)

	require.Error(t, handleText(t.Context(), fmt.Sprintf("i:%d:0", issue.ID)))
	assert.Nil(t, alertFor(t, repo.ID, token("lost")))
	globallock.Override.Store(nil)
	require.NoError(t, handleText(t.Context(), fmt.Sprintf("i:%d:0", issue.ID)))
	assert.NotNil(t, alertFor(t, repo.ID, token("lost")), "found once the lock holds")
}
