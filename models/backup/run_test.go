// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package backup

import (
	"testing"

	"forgejo.org/models/unittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An object's row is deleted only while no run of its policy needs or claims its chain.
func TestDeleteUnneededObject(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	o := &Object{PolicyID: 7, RepoID: 1, RunID: 1, ChainID: 40, BundleID: 41, ObjectKey: "repos/1/chain-40/inc-41.bundle"}
	require.NoError(t, InsertObject(ctx, o))
	other := &Object{PolicyID: 7, RepoID: 1, RunID: 1, ChainID: 50, BundleID: 50, ObjectKey: "repos/1/chain-50/full-50.bundle"}
	require.NoError(t, InsertObject(ctx, other))
	del := func(id int64) bool {
		deleted, err := DeleteUnneededObject(ctx, id)
		require.NoError(t, err)
		return deleted
	}

	// a run's claim on the chain (no bundle yet) keeps it, as its point does
	claim := &RunRepo{RunID: 2, PolicyID: 7, RepoID: 1, ChainID: 40}
	require.NoError(t, InsertRunRepo(ctx, claim))
	unneeded, err := FindUnneededObjects(ctx, 7)
	require.NoError(t, err)
	require.Len(t, unneeded, 1)
	assert.Equal(t, other.ID, unneeded[0].ID)
	assert.False(t, del(o.ID))
	claim.BundleID = 41
	require.NoError(t, UpdateRunRepo(ctx, claim))
	assert.False(t, del(o.ID))
	unittest.AssertExistsAndLoadBean(t, &Object{ID: o.ID})

	// the same chain ID in another policy, or another chain of this one, doesn't
	require.NoError(t, InsertRunRepo(ctx, &RunRepo{RunID: 3, PolicyID: 8, RepoID: 1, ChainID: 50, BundleID: 50}))
	assert.True(t, del(other.ID))
	assert.False(t, del(other.ID), "it is gone")

	require.NoError(t, DeleteRunRepo(ctx, claim.ID))
	assert.True(t, del(o.ID))
	unittest.AssertNotExistsBean(t, &Object{ID: o.ID})
}

// A claim is no point to restore: a later run that fails for the repository carries the last real point.
func TestGetLastRunReposSkipsClaims(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	point := &RunRepo{RunID: 1, PolicyID: 9, RepoID: 1, ChainID: 40, BundleID: 41}
	require.NoError(t, InsertRunRepo(ctx, point))
	require.NoError(t, InsertRunRepo(ctx, &RunRepo{RunID: 2, PolicyID: 9, RepoID: 1, ChainID: 60}))
	last, err := GetLastRunRepos(ctx, 9)
	require.NoError(t, err)
	require.Len(t, last, 1)
	assert.Equal(t, point.ID, last[1].ID)
}
