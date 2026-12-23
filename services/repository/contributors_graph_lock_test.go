// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repository

import (
	"fmt"
	"testing"
	"time"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/globallock/globallocktest"

	"code.forgejo.org/go-chi/cache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// While another instance generates a repository's contributor stats, this one doesn't start a generation of its own.
func TestGetContributorStatsOtherInstance(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	const revision = "65f1bf27bc3bf70f64657658635e66094edbcb4d"
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			c, err := cache.NewCacher(cache.Options{Adapter: "memory", Interval: 24 * 60})
			require.NoError(t, err)
			key := fmt.Sprintf(contributorStatsCacheKey, repo.FullName(), revision)
			// the memory adapter is shared by every cacher of the process
			require.NoError(t, c.Delete(key))
			t.Cleanup(func() { _ = c.Delete(key) })
			release := globallocktest.Hold(t, globallocktest.Instances(t, backend), "contributor_stats_"+key)
			_, err = GetContributorStats(t.Context(), c, repo, revision)
			require.ErrorIs(t, err, ErrAwaitGeneration)
			time.Sleep(time.Second)
			assert.False(t, c.IsExist(key), "nothing was generated here")

			release()
			assert.Eventually(t, func() bool {
				data, err := GetContributorStats(t.Context(), c, repo, revision)
				return data != nil && err == nil
			}, 30*time.Second, 100*time.Millisecond)
		})
	}
}
