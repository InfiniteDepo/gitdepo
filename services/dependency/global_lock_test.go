// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package dependency

import (
	"context"
	"testing"
	"time"

	"forgejo.org/modules/globallock/globallocktest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A scan or alert refresh of a repository waits while another holder scans it.
func TestLockRepoScanWaitsForOtherHolder(t *testing.T) {
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			release := globallocktest.Hold(t, globallocktest.OtherHolder(t, backend), "dependency_scan_7")
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			_, unlock, err := LockRepoScan(ctx, 7)
			unlock()
			require.ErrorIs(t, err, context.DeadlineExceeded)

			release()
			_, unlock, err = LockRepoScan(t.Context(), 7)
			defer unlock()
			require.NoError(t, err)
		})
	}
}

// Without the lock service a scan doesn't run and doesn't queue itself again at once (that would spin): the handler
// hands the repository back, so the queue retries it after its delay.
func TestScanWithoutLockServiceIsRetried(t *testing.T) {
	repo := enable(t)
	globallocktest.FailLocks(t)
	_, _, err := LockRepoScan(t.Context(), repo.ID)
	require.ErrorIs(t, err, ErrScanLockUnavailable)
	require.ErrorIs(t, err, globallocktest.ErrUnreachable)

	var rematch bool
	requeue, err := scan(t.Context(), repo.ID, &rematch, new(bool))
	require.ErrorIs(t, err, ErrScanLockUnavailable)
	assert.False(t, requeue, "not queued again at once")
	assert.Equal(t, []int64{repo.ID}, handler(repo.ID))
}
