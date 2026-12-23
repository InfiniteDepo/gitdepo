// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package dependency

import (
	"context"
	"testing"
	"time"

	"forgejo.org/modules/globallock/globallocktest"

	"github.com/stretchr/testify/require"
)

// A scan or alert refresh of a repository waits while another instance scans it.
func TestLockRepoScanWaitsForOtherInstance(t *testing.T) {
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			release := globallocktest.Hold(t, globallocktest.Instances(t, backend), "dependency_scan_7")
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
