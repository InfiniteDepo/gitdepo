// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package mirror

import (
	"testing"
	"time"

	"forgejo.org/modules/globallock/globallocktest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A sync of a push mirror that another holder syncs doesn't wait: the API gets ErrPushMirrorBusy at once and the
// queue handler hands the request back for a retry, so it never holds a worker.
func TestSyncPushMirrorBusyWhileOtherHolderSyncs(t *testing.T) {
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			other := globallocktest.OtherHolder(t, backend)
			release := globallocktest.Hold(t, other, "mirror_push_sync_5")

			start := time.Now()
			ok, err := TrySyncPushMirror(t.Context(), 5)
			require.ErrorIs(t, err, ErrPushMirrorBusy)
			assert.False(t, ok)
			req := &SyncRequest{Type: PushMirrorType, ReferenceID: 5}
			assert.Equal(t, []*SyncRequest{req}, queueHandler(req))
			assert.Less(t, time.Since(start), 5*time.Second, "nothing waited for the lock")

			release()
			ok, _, relock, err := other.TryLock(t.Context(), "mirror_push_sync_5")
			require.NoError(t, err)
			require.True(t, ok, "the busy syncs left the lock free")
			relock()
		})
	}
}

// The stored time of a sync never goes backwards, though another instance's clock may be ahead, and always changes.
func TestSyncResultTime(t *testing.T) {
	assert.EqualValues(t, 200, syncResultTime(100, 200))
	assert.EqualValues(t, 101, syncResultTime(100, 100), "same second")
	assert.EqualValues(t, 301, syncResultTime(300, 200), "the other clock is ahead")
}
