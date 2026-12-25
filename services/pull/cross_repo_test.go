// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"testing"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsForkFamily(t *testing.T) {
	root := &repo_model.Repository{ID: 1}
	fork := &repo_model.Repository{ID: 2, ForkID: 1}
	sibling := &repo_model.Repository{ID: 3, ForkID: 1}
	other := &repo_model.Repository{ID: 4}
	assert.True(t, repo_model.IsForkFamily(root, root))
	assert.True(t, repo_model.IsForkFamily(fork, root))
	assert.True(t, repo_model.IsForkFamily(root, fork))
	assert.True(t, repo_model.IsForkFamily(fork, sibling))
	assert.False(t, repo_model.IsForkFamily(other, root))
	assert.False(t, repo_model.IsForkFamily(&repo_model.Repository{ID: 5}, other))
}

func TestAllowsPullBetween(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	org17 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 17})
	repo3 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
	repo5 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})
	repo23 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 23}) // org17
	repo1 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})   // user2

	allows := func(head, base *repo_model.Repository) bool {
		t.Helper()
		ok, err := AllowsPullBetween(t.Context(), head, base)
		require.NoError(t, err)
		return ok
	}

	assert.False(t, allows(repo5, repo3), "off by default")
	require.NoError(t, SetOrgAllowCrossRepoPulls(t.Context(), org3, true))
	assert.True(t, allows(repo5, repo3))
	assert.False(t, allows(repo1, repo3), "a personal repository")
	assert.False(t, allows(repo23, repo3), "another organization")

	t.Run("site off", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Repository.PullRequest.AllowCrossRepoInOrg, false)()
		assert.False(t, allows(repo5, repo3))
	})

	t.Run("across organizations", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Repository.PullRequest.AllowCrossRepoAcrossOrgs, true)()
		assert.False(t, allows(repo23, repo3), "both organizations must allow it")
		require.NoError(t, SetOrgAllowCrossRepoPulls(t.Context(), org17, true))
		assert.True(t, allows(repo23, repo3))
		assert.True(t, allows(repo3, repo23))
		assert.False(t, allows(repo1, repo3))
	})

	require.NoError(t, SetOrgAllowCrossRepoPulls(t.Context(), org3, false))
	assert.False(t, allows(repo5, repo3))
}
