// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"testing"

	"forgejo.org/models/db"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsForkFamily(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	insert := func(name string, forkID int64) *repo_model.Repository {
		t.Helper()
		r := &repo_model.Repository{OwnerID: 2, OwnerName: "user2", Name: name, LowerName: name, ForkID: forkID, IsFork: forkID != 0}
		require.NoError(t, db.Insert(t.Context(), r))
		return r
	}
	root := insert("chain-root", 0)
	fork := insert("chain-fork", root.ID)
	forkOfFork := insert("chain-fork-of-fork", fork.ID)
	sibling := insert("chain-sibling", root.ID)
	other := insert("chain-other", 0)
	otherFork := insert("chain-other-fork", other.ID)

	family := func(a, b *repo_model.Repository) bool {
		t.Helper()
		ok, err := repo_model.IsForkFamily(t.Context(), a, b)
		require.NoError(t, err)
		return ok
	}
	assert.True(t, family(root, root))
	assert.True(t, family(fork, root))
	assert.True(t, family(root, fork))
	assert.True(t, family(fork, sibling))
	assert.True(t, family(forkOfFork, root), "a fork of a fork")
	assert.True(t, family(root, forkOfFork))
	assert.True(t, family(forkOfFork, sibling))
	assert.False(t, family(other, root))
	assert.False(t, family(otherFork, forkOfFork))
	// decided from the stored rows: RetrieveBaseRepo clears ForkID in memory for a parent in the trash
	cleared := *fork
	cleared.ForkID = 0
	assert.True(t, family(&cleared, sibling))

	// a cycle (which nothing should create) ends at the walk's bound
	_, err := db.GetEngine(t.Context()).ID(root.ID).Cols("fork_id").Update(&repo_model.Repository{ForkID: forkOfFork.ID})
	require.NoError(t, err)
	root.ForkID = forkOfFork.ID
	assert.False(t, family(root, other))
}

func TestAllowsPullBetween(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	org17 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 17})
	repo3 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
	repo5 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})
	repo23 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 23}) // org17
	repo1 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})   // user2

	repo32 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 32}) // org3, public
	allowsWith := func(head, base *repo_model.Repository, perm access_model.Permission) bool {
		t.Helper()
		ok, err := AllowsPullBetween(t.Context(), head, base, perm)
		require.NoError(t, err)
		return ok
	}
	allows := func(head, base *repo_model.Repository) bool {
		t.Helper()
		return allowsWith(head, base, access_model.Permission{})
	}
	ownerPerm := func(repo *repo_model.Repository) access_model.Permission {
		t.Helper()
		perm, err := access_model.GetUserRepoPermission(t.Context(), repo, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2}))
		require.NoError(t, err)
		return perm
	}

	assert.False(t, allows(repo5, repo3), "off by default")
	require.NoError(t, SetOrgAllowCrossRepoPulls(t.Context(), org3, true))
	t.Cleanup(func() { require.NoError(t, SetOrgAllowCrossRepoPulls(t.Context(), org3, false)) })
	assert.True(t, allows(repo5, repo3))
	assert.False(t, allows(repo1, repo3), "a personal repository")
	assert.False(t, allows(repo23, repo3), "another organization")

	t.Run("a private head into a more visible base needs write access to the head", func(t *testing.T) {
		assert.True(t, allows(repo32, repo5), "public into private")
		assert.False(t, allows(repo5, repo32))
		assert.True(t, allowsWith(repo5, repo32, ownerPerm(repo5)))
	})

	t.Run("private fork policy of the head organization", func(t *testing.T) {
		head := *repo5
		owner := *org3
		head.Owner = &owner
		owner.PrivateForkPolicy = user_model.PrivateForkOrg
		assert.True(t, allows(&head, repo3), "into the organization itself")
		owner.PrivateForkPolicy = user_model.PrivateForkNone
		assert.False(t, allows(&head, repo3))
		assert.False(t, allowsWith(&head, repo3, ownerPerm(repo5)))
		public := *repo32
		public.Owner = &owner
		assert.True(t, allows(&public, repo3), "binds only private heads")
	})

	t.Run("site off", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Repository.PullRequest.AllowCrossRepoInOrg, false)()
		assert.False(t, allows(repo5, repo3))
	})

	t.Run("across organizations", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Repository.PullRequest.AllowCrossRepoAcrossOrgs, true)()
		assert.False(t, allows(repo23, repo3), "both organizations must allow it")
		require.NoError(t, SetOrgAllowCrossRepoPulls(t.Context(), org17, true))
		t.Cleanup(func() { require.NoError(t, SetOrgAllowCrossRepoPulls(t.Context(), org17, false)) })
		assert.True(t, allows(repo23, repo3))
		assert.False(t, allows(repo3, repo23), "a private head into a public base")
		assert.True(t, allowsWith(repo3, repo23, ownerPerm(repo3)))
		assert.False(t, allows(repo1, repo3))
	})

	require.NoError(t, SetOrgAllowCrossRepoPulls(t.Context(), org3, false))
	assert.False(t, allows(repo5, repo3))
}
