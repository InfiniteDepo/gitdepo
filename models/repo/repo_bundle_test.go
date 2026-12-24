// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo_test

import (
	"testing"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoBundleChains(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	add := func(repoID, fullID int64, created timeutil.TimeStamp) *repo_model.RepoBundle {
		b := &repo_model.RepoBundle{RepoID: repoID, FullID: fullID, CreatedUnix: created, Refs: map[string]string{"refs/heads/main": "x"}}
		require.NoError(t, repo_model.InsertRepoBundle(ctx, b))
		return b
	}
	const day = 24 * 60 * 60
	// a live repository: two chains; a deleted one (id 99999): one old chain
	full1 := add(1, 0, 1*day)
	inc1 := add(1, full1.ID, 2*day)
	full2 := add(1, 0, 8*day)
	inc2 := add(1, full2.ID, 9*day)
	gone := add(99999, 0, 1*day)

	chain, err := repo_model.GetRepoBundleChain(ctx, inc2)
	require.NoError(t, err)
	assert.Equal(t, []int64{full2.ID, inc2.ID}, []int64{chain[0].ID, chain[1].ID})
	chain, err = repo_model.GetRepoBundleChain(ctx, full1)
	require.NoError(t, err)
	assert.Len(t, chain, 1)

	at, err := repo_model.GetRepoBundleAt(ctx, 1, 8*day-1)
	require.NoError(t, err)
	assert.Equal(t, inc1.ID, at.ID)

	ids := func(cutoff timeutil.TimeStamp) []int64 {
		fulls, err := repo_model.FindExpiredRepoBundleChains(ctx, cutoff)
		require.NoError(t, err)
		var ids []int64
		for _, b := range fulls {
			ids = append(ids, b.ID)
		}
		return ids
	}
	// the first chain has a bundle at the cutoff: kept; the deleted repository's chain is older: removed
	assert.Equal(t, []int64{gone.ID}, ids(2*day))
	assert.Equal(t, []int64{full1.ID, gone.ID}, ids(2*day+1))
	// the newest chain of a live repository is never expired
	assert.Equal(t, []int64{full1.ID, gone.ID}, ids(100*day))

	require.NoError(t, repo_model.DeleteRepoBundleChain(ctx, full1.ID))
	unittest.AssertNotExistsBean(t, &repo_model.RepoBundle{ID: inc1.ID})
	unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: inc2.ID})
}
