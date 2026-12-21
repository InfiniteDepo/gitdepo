// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git_test

import (
	"testing"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/builder"
)

func defaultRule(t *testing.T, repoID int64) *git_model.ProtectedBranch {
	t.Helper()
	pb, has, err := db.Get[git_model.ProtectedBranch](t.Context(), builder.Eq{"repo_id": repoID, "default_branch_protection": true})
	require.NoError(t, err)
	require.True(t, has)
	return pb
}

func TestDefaultBranchProtectionEnabled(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})

	for _, site := range []bool{true, false} {
		defer test.MockVariableValue(&setting.Repository.DefaultBranchProtection, site)()
		for _, c := range []struct {
			mode    string
			userOn  bool
			orgOn   bool
			comment string
		}{
			{"", site, site, "the site setting"},
			{setting.DefaultBranchProtectionOn, site, true, "the organization turns it on"},
			{setting.DefaultBranchProtectionOff, site, false, "the organization turns it off"},
		} {
			require.NoError(t, git_model.SetOrgDefaultBranchProtection(t.Context(), org, c.mode))
			on, err := git_model.DefaultBranchProtectionEnabled(t.Context(), user)
			require.NoError(t, err)
			assert.Equal(t, c.userOn, on, "a user follows the site: %s", c.comment)
			on, err = git_model.DefaultBranchProtectionEnabled(t.Context(), org)
			require.NoError(t, err)
			assert.Equal(t, c.orgOn, on, c.comment)
		}
	}
	require.ErrorContains(t, git_model.SetOrgDefaultBranchProtection(t.Context(), org, "maybe"), "unknown default branch protection")
}

func TestDefaultBranchProtectionRelax(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3}) // org3/repo3, owned by user2
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

	require.NoError(t, git_model.ProtectDefaultBranch(t.Context(), repo))
	pb := defaultRule(t, repo.ID)
	assert.Equal(t, repo.DefaultBranch, pb.RuleName)
	assert.False(t, pb.CanPush, "pull requests are required")
	assert.Empty(t, pb.DeleteAllowlistUserIDs, "nobody may delete it")
	assert.Empty(t, pb.ForcePushAllowlistUserIDs, "nobody may force-push")

	may, err := git_model.MayRelaxDefaultBranchProtection(t.Context(), admin, repo)
	require.NoError(t, err)
	assert.True(t, may, "a site admin")
	may, err = git_model.MayRelaxDefaultBranchProtection(t.Context(), owner, repo)
	require.NoError(t, err)
	assert.False(t, may, "an organization owner, unless the site allows it")
	may, err = git_model.MayRelaxDefaultBranchProtection(t.Context(), nil, repo)
	require.NoError(t, err)
	assert.False(t, may)

	t.Run("other settings stay open to repository admins", func(t *testing.T) {
		pb := defaultRule(t, repo.ID)
		pb.RequiredApprovals = 2
		require.NoError(t, git_model.UpdateProtectBranch(t.Context(), repo, pb, git_model.WhitelistOptions{}))
		assert.EqualValues(t, 2, defaultRule(t, repo.ID).RequiredApprovals)
	})

	for name, relax := range map[string]func(*git_model.ProtectedBranch, *git_model.WhitelistOptions){
		"push":       func(pb *git_model.ProtectedBranch, _ *git_model.WhitelistOptions) { pb.CanPush = true },
		"rename":     func(pb *git_model.ProtectedBranch, _ *git_model.WhitelistOptions) { pb.RuleName = "other" },
		"delete":     func(_ *git_model.ProtectedBranch, o *git_model.WhitelistOptions) { o.DeleteUserIDs = []int64{2} },
		"force push": func(_ *git_model.ProtectedBranch, o *git_model.WhitelistOptions) { o.ForcePushUserIDs = []int64{2} },
	} {
		t.Run(name, func(t *testing.T) {
			pb := defaultRule(t, repo.ID)
			opts := git_model.WhitelistOptions{}
			relax(pb, &opts)
			require.ErrorIs(t, git_model.UpdateProtectBranch(t.Context(), repo, pb, opts), git_model.ErrRelaxDefaultBranchProtection)
			stored := defaultRule(t, repo.ID)
			assert.False(t, stored.CanPush)
			assert.Equal(t, repo.DefaultBranch, stored.RuleName)
			assert.Empty(t, stored.DeleteAllowlistUserIDs)
			assert.Empty(t, stored.ForcePushAllowlistUserIDs)
		})
	}

	t.Run("a rule can't mark itself", func(t *testing.T) {
		other := &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "release/*"}
		require.NoError(t, git_model.UpdateProtectBranch(t.Context(), repo, other, git_model.WhitelistOptions{}))
		other.DefaultBranchProtection = true
		other.CanPush = true
		require.NoError(t, git_model.UpdateProtectBranch(t.Context(), repo, other, git_model.WhitelistOptions{}))
		stored, err := git_model.GetProtectedBranchRuleByName(t.Context(), repo.ID, "release/*")
		require.NoError(t, err)
		assert.False(t, stored.DefaultBranchProtection)
	})

	t.Run("relaxed by someone who may", func(t *testing.T) {
		pb := defaultRule(t, repo.ID)
		pb.CanPush = true
		require.NoError(t, git_model.UpdateProtectBranch(t.Context(), repo, pb, git_model.WhitelistOptions{RelaxDefaultBranchProtection: true}))
		stored := defaultRule(t, repo.ID)
		assert.True(t, stored.CanPush)
		assert.True(t, stored.DefaultBranchProtection, "the rule stays the default branch protection")
	})

	t.Run("deleted by someone who may", func(t *testing.T) {
		pb := defaultRule(t, repo.ID)
		require.ErrorIs(t, git_model.DeleteProtectedBranch(t.Context(), repo, pb.ID, false), git_model.ErrRelaxDefaultBranchProtection)
		require.NoError(t, git_model.DeleteProtectedBranch(t.Context(), repo, pb.ID, true))
		unittest.AssertNotExistsBean(t, &git_model.ProtectedBranch{ID: pb.ID})
	})
}

func TestFollowDefaultBranch(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})

	require.NoError(t, git_model.ProtectDefaultBranch(t.Context(), repo))
	repo.DefaultBranch = "develop"
	require.NoError(t, git_model.FollowDefaultBranch(t.Context(), repo))
	assert.Equal(t, "develop", defaultRule(t, repo.ID).RuleName)

	// a branch that has a rule of its own keeps it, and the protection stays where it is
	require.NoError(t, git_model.UpdateProtectBranch(t.Context(), repo, &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "next", CanPush: true}, git_model.WhitelistOptions{}))
	repo.DefaultBranch = "next"
	require.NoError(t, git_model.FollowDefaultBranch(t.Context(), repo))
	assert.Equal(t, "develop", defaultRule(t, repo.ID).RuleName)
	next, err := git_model.GetProtectedBranchRuleByName(t.Context(), repo.ID, "next")
	require.NoError(t, err)
	assert.True(t, next.CanPush)
	assert.False(t, next.DefaultBranchProtection)

	// a repository without the protection gets none
	other := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 4})
	other.DefaultBranch = "elsewhere"
	require.NoError(t, git_model.FollowDefaultBranch(t.Context(), other))
	unittest.AssertNotExistsBean(t, &git_model.ProtectedBranch{RepoID: other.ID, RuleName: "elsewhere"})
}
