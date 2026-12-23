// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package mirror

import (
	"context"
	"testing"
	"time"

	"forgejo.org/modules/globallock/globallocktest"

	"github.com/stretchr/testify/assert"
)

// A sync of a push mirror waits while another instance syncs it: it gives up only when its context ends, not before.
func TestSyncPushMirrorWaitsForOtherInstance(t *testing.T) {
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			globallocktest.Hold(t, globallocktest.Instances(t, backend), "mirror_push_sync_5")
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			start := time.Now()
			assert.False(t, SyncPushMirror(ctx, 5))
			assert.GreaterOrEqual(t, time.Since(start), 300*time.Millisecond, "it waited for the lock")
		})
	}
}
