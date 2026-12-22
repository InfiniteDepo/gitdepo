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
			require.NoError(t, git_model.SetOrgDefaultBranchProtection(t.Context(), nil, org, c.mode))
			on, err := git_model.DefaultBranchProtectionEnabled(t.Context(), user)
			require.NoError(t, err)
			assert.Equal(t, c.userOn, on, "a user follows the site: %s", c.comment)
			on, err = git_model.DefaultBranchProtectionEnabled(t.Context(), org)
			require.NoError(t, err)
			assert.Equal(t, c.orgOn, on, c.comment)
		}
	}
	require.ErrorContains(t, git_model.SetOrgDefaultBranchProtection(t.Context(), nil, org, "maybe"), "unknown default branch protection")
}

func TestOrgDefaultBranchProtectionOff(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.Repository.DefaultBranchProtection, true)()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})

	require.NoError(t, git_model.SetOrgDefaultBranchProtection(t.Context(), owner, org, setting.DefaultBranchProtectionOn), "an owner may turn it on")
	require.ErrorIs(t, git_model.SetOrgDefaultBranchProtection(t.Context(), owner, org, setting.DefaultBranchProtectionOff), git_model.ErrRelaxDefaultBranchProtection,
		"but not off, unless the site lets organization owners relax it")
	mode, err := git_model.GetOrgDefaultBranchProtection(t.Context(), org.ID)
	require.NoError(t, err)
	assert.Equal(t, setting.DefaultBranchProtectionOn, mode)
	require.NoError(t, git_model.SetOrgDefaultBranchProtection(t.Context(), owner, org, ""), "the site setting protects too")
	require.NoError(t, git_model.SetOrgDefaultBranchProtection(t.Context(), admin, org, setting.DefaultBranchProtectionOff), "a site admin may")

	defer test.MockVariableValue(&setting.Repository.DefaultBranchProtection, false)()
	require.NoError(t, git_model.SetOrgDefaultBranchProtection(t.Context(), admin, org, setting.DefaultBranchProtectionOn))
	require.ErrorIs(t, git_model.SetOrgDefaultBranchProtection(t.Context(), owner, org, ""), git_model.ErrRelaxDefaultBranchProtection,
		"the site setting is off, so going back to it relaxes the protection")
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
		// a push that changes only unprotected files is let through
		"unprotected files": func(pb *git_model.ProtectedBranch, _ *git_model.WhitelistOptions) { pb.UnprotectedFilePatterns = "**" },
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
			assert.Empty(t, stored.UnprotectedFilePatterns)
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

	t.Run("a change the caller accepts for the stored rule", func(t *testing.T) {
		pb := defaultRule(t, repo.ID)
		// the rule changes after pb was read: the check sees the row as stored when pb is saved
		other := defaultRule(t, repo.ID)
		other.RequiredApprovals = 5
		require.NoError(t, git_model.UpdateProtectBranch(t.Context(), repo, other, git_model.WhitelistOptions{}))

		var seen *git_model.ProtectedBranch
		check := func(accept bool) func(stored, pb *git_model.ProtectedBranch) bool {
			return func(stored, _ *git_model.ProtectedBranch) bool {
				seen = stored
				return accept
			}
		}
		opts := git_model.WhitelistOptions{DeleteUserIDs: []int64{2}, MayChangeDefaultProtection: check(false)}
		require.ErrorIs(t, git_model.UpdateProtectBranch(t.Context(), repo, pb, opts), git_model.ErrRelaxDefaultBranchProtection)
		require.NotNil(t, seen)
		assert.Equal(t, pb.ID, seen.ID)
		assert.EqualValues(t, 5, seen.RequiredApprovals)
		assert.Empty(t, seen.DeleteAllowlistUserIDs)
		assert.Empty(t, defaultRule(t, repo.ID).DeleteAllowlistUserIDs)

		pb = defaultRule(t, repo.ID)
		opts.MayChangeDefaultProtection = check(true)
		require.NoError(t, git_model.UpdateProtectBranch(t.Context(), repo, pb, opts))
		assert.Equal(t, []int64{2}, defaultRule(t, repo.ID).DeleteAllowlistUserIDs)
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
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1}) // branches master, branch2, foo, bar
	rule := func(name string) *git_model.ProtectedBranch {
		t.Helper()
		pb, err := git_model.GetProtectedBranchRuleByName(t.Context(), repo.ID, name)
		require.NoError(t, err)
		require.NotNil(t, pb, name)
		return pb
	}
	follow := func(branch string) {
		t.Helper()
		repo.DefaultBranch = branch
		require.NoError(t, git_model.FollowDefaultBranch(t.Context(), repo))
		marked, err := db.GetEngine(t.Context()).Where(builder.Eq{"repo_id": repo.ID, "default_branch_protection": true}).Count(new(git_model.ProtectedBranch))
		require.NoError(t, err)
		assert.EqualValues(t, 1, marked, "one default branch protection")
		assert.Equal(t, branch, defaultRule(t, repo.ID).RuleName, "on the default branch")
	}

	// the protection of a branch that doesn't exist (an empty repository, a migration) moves
	repo.DefaultBranch = "missing"
	require.NoError(t, git_model.ProtectDefaultBranch(t.Context(), repo))
	follow("master")
	unittest.AssertNotExistsBean(t, &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "missing"})

	// an existing branch keeps its rule as an ordinary rule, and the new default branch gets a new one
	follow("branch2")
	assert.False(t, rule("master").DefaultBranchProtection)
	assert.False(t, rule("master").CanPush, "with its settings")
	assert.False(t, rule("branch2").CanPush)

	// back again, the old rule is the protection again
	follow("master")
	assert.False(t, rule("branch2").DefaultBranchProtection)

	// (1) an admin who may not relax it can loosen the rule of a branch that is no longer the default, but switching
	// back gives it the protection's settings again
	follow("branch2")
	weak := rule("master")
	weak.CanPush = true
	require.NoError(t, git_model.UpdateProtectBranch(t.Context(), repo, weak, git_model.WhitelistOptions{DeleteUserIDs: []int64{2}}))
	follow("master")
	assert.False(t, rule("master").CanPush)
	assert.Empty(t, rule("master").DeleteAllowlistUserIDs)

	// (2) a branch that has a weaker rule of its own: that rule becomes the protection, with the protection's settings
	require.NoError(t, git_model.UpdateProtectBranch(t.Context(), repo, &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "foo", CanPush: true, RequiredApprovals: 1}, git_model.WhitelistOptions{}))
	follow("foo")
	assert.False(t, rule("foo").CanPush)
	assert.EqualValues(t, 1, rule("foo").RequiredApprovals, "its other settings stay")
	assert.False(t, rule("master").DefaultBranchProtection)

	// (3) an empty repository: the protection's branch doesn't exist, and the new default branch has a weaker rule
	empty := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 2})
	empty.DefaultBranch = "missing"
	require.NoError(t, git_model.ProtectDefaultBranch(t.Context(), empty))
	require.NoError(t, git_model.UpdateProtectBranch(t.Context(), empty, &git_model.ProtectedBranch{RepoID: empty.ID, RuleName: "master", CanPush: true}, git_model.WhitelistOptions{}))
	empty.DefaultBranch = "master"
	require.NoError(t, git_model.FollowDefaultBranch(t.Context(), empty))
	pb := defaultRule(t, empty.ID)
	assert.Equal(t, "master", pb.RuleName)
	assert.False(t, pb.CanPush)

	// a deleted protection isn't brought back
	require.NoError(t, git_model.DeleteProtectedBranch(t.Context(), repo, rule("foo").ID, true))
	repo.DefaultBranch = "master"
	require.NoError(t, git_model.FollowDefaultBranch(t.Context(), repo))
	assert.False(t, rule("master").DefaultBranchProtection)

	// a repository without the protection gets none
	other := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 4})
	other.DefaultBranch = "elsewhere"
	require.NoError(t, git_model.FollowDefaultBranch(t.Context(), other))
	unittest.AssertNotExistsBean(t, &git_model.ProtectedBranch{RepoID: other.ID, RuleName: "elsewhere"})
}
