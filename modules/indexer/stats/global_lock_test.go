// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package stats

import (
	"testing"

	"forgejo.org/models/unittest"
	"forgejo.org/modules/globallock/globallocktest"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The stats of a repository are computed by one holder at a time: while another holds them, the run returns at once
// and the queue handler hands the repository back for a retry.
func TestRepoStatsSkipWhileOtherHolderRuns(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue[Indexer](&indexer, &DBIndexer{})()
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			release := globallocktest.Hold(t, globallocktest.OtherHolder(t, backend), "repo_stats_1")
			require.ErrorIs(t, indexer.Index(1), errRetryLater)
			assert.Equal(t, []int64{1}, handler(1))

			release()
			require.NoError(t, indexer.Index(1))
			assert.Empty(t, handler(1))
		})
	}
}
