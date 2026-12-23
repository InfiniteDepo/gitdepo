// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package secretscan

import (
	"context"
	"testing"
	"time"

	"forgejo.org/modules/globallock/globallocktest"

	"github.com/stretchr/testify/require"
)

// A repository that another instance scans is busy for a text item, and a scan or a waiting text item waits for it.
func TestRepoScanLockAcrossInstances(t *testing.T) {
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			release := globallocktest.Hold(t, globallocktest.Instances(t, backend), repoScanKey(9))
			_, err := (&textJob{}).lock(t.Context(), 9)
			require.ErrorIs(t, err, errTextBusy)

			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			_, err = (&textJob{wait: true}).lock(ctx, 9)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			_, unlock, err := lockRepoScan(ctx, 9)
			unlock()
			require.ErrorIs(t, err, context.DeadlineExceeded)

			release()
			unlock, err = (&textJob{}).lock(t.Context(), 9)
			require.NoError(t, err)
			unlock()
		})
	}
}
