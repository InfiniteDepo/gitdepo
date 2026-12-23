// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo_test

import (
	"testing"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// run is one indexer run: its own copy of the repository, so it caches the status it read at its start.
func run(t *testing.T, id int64) *repo_model.Repository {
	repo, err := repo_model.GetRepositoryByID(t.Context(), id)
	require.NoError(t, err)
	_, err = repo_model.GetIndexerStatus(t.Context(), repo, repo_model.RepoIndexerTypeStats)
	require.NoError(t, err)
	return repo
}

func storedStatus(t *testing.T, repoID int64) []string {
	var shas []string
	require.NoError(t, db.GetEngine(t.Context()).Table("repo_indexer_status").Where("repo_id = ? AND indexer_type = ?", repoID, repo_model.RepoIndexerTypeStats).
		Cols("commit_sha").Find(&shas))
	return shas
}

// A run that held its lock past its lease (another run took it and stored its result) can't overwrite that result.
func TestUpdateIndexerStatusChangedMeanwhile(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()

	t.Run("first status", func(t *testing.T) {
		paused, newer := run(t, 1), run(t, 1)
		require.NoError(t, repo_model.UpdateIndexerStatus(ctx, newer, repo_model.RepoIndexerTypeStats, "bbb"))
		require.ErrorIs(t, repo_model.UpdateIndexerStatus(ctx, paused, repo_model.RepoIndexerTypeStats, "aaa"), repo_model.ErrIndexerStatusChanged)
		assert.Equal(t, []string{"bbb"}, storedStatus(t, 1))
	})

	t.Run("later status", func(t *testing.T) {
		paused, newer := run(t, 1), run(t, 1)
		require.NoError(t, repo_model.UpdateIndexerStatus(ctx, newer, repo_model.RepoIndexerTypeStats, "ccc"))
		require.ErrorIs(t, repo_model.UpdateIndexerStatus(ctx, paused, repo_model.RepoIndexerTypeStats, "aaa"), repo_model.ErrIndexerStatusChanged)
		assert.Equal(t, []string{"ccc"}, storedStatus(t, 1))

		// a run that read the current status stores its own, also twice in a row
		next := run(t, 1)
		require.NoError(t, repo_model.UpdateIndexerStatus(ctx, next, repo_model.RepoIndexerTypeStats, "ddd"))
		require.NoError(t, repo_model.UpdateIndexerStatus(ctx, next, repo_model.RepoIndexerTypeStats, "eee"))
		assert.Equal(t, []string{"eee"}, storedStatus(t, 1))
	})

	t.Run("language stats", func(t *testing.T) {
		paused, newer := run(t, 2), run(t, 2)
		require.NoError(t, repo_model.UpdateLanguageStats(ctx, newer, "new", map[string]int64{"Go": 10}))
		require.ErrorIs(t, repo_model.UpdateLanguageStats(ctx, paused, "old", map[string]int64{"Rust": 5}), repo_model.ErrIndexerStatusChanged)

		stats, err := repo_model.GetLanguageStats(ctx, newer)
		require.NoError(t, err)
		require.Len(t, stats, 1, "the late run's stats are rolled back")
		assert.Equal(t, "Go", stats[0].Language)
		assert.Equal(t, "new", stats[0].CommitID)
		assert.Equal(t, []string{"new"}, storedStatus(t, 2))
	})
}
