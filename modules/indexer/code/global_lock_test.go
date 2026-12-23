// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"testing"

	"forgejo.org/modules/globallock/globallocktest"

	"github.com/stretchr/testify/require"
)

// A run for a repository that another holder indexes returns at once as busy, so the queue retries it instead of
// a worker waiting for it.
func TestIndexBusyWhileOtherHolderIndexes(t *testing.T) {
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			release := globallocktest.Hold(t, globallocktest.OtherHolder(t, backend), "code_indexer_1")
			require.ErrorIs(t, index(t.Context(), nil, 1), errIndexBusy)
			release()
			ok, _, relock, err := globallocktest.OtherHolder(t, backend).TryLock(t.Context(), "code_indexer_1")
			require.NoError(t, err)
			require.True(t, ok, "the busy run left the lock free")
			relock()
		})
	}
}
