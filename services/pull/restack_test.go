// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"testing"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanRestack(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	reader := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 5}) // no write access to user2/repo1
	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 2})
	require.Equal(t, pr.HeadRepoID, pr.BaseRepoID)

	can := func(doer *user_model.User, pr *issues_model.PullRequest) bool {
		t.Helper()
		ok, err := CanRestack(db.DefaultContext, doer, pr)
		require.NoError(t, err)
		return ok
	}
	assert.True(t, can(owner, pr))
	assert.False(t, can(nil, pr))
	assert.False(t, can(reader, pr))

	t.Run("Fork", func(t *testing.T) {
		fork := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 3})
		require.NotEqual(t, fork.HeadRepoID, fork.BaseRepoID)
		admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
		assert.False(t, can(admin, fork))
	})

	t.Run("AGit", func(t *testing.T) {
		agit := *pr
		agit.Flow = issues_model.PullRequestFlowAGit
		assert.False(t, can(owner, &agit))
	})

	t.Run("Protected", func(t *testing.T) {
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: pr.HeadRepoID})
		rule := &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: pr.HeadBranch, CanPush: true}
		require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, rule, git_model.WhitelistOptions{}))
		defer func() {
			require.NoError(t, git_model.DeleteProtectedBranch(db.DefaultContext, repo, rule.ID, true))
		}()
		// a push is allowed, a force push isn't
		assert.False(t, can(owner, pr))

		require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, rule, git_model.WhitelistOptions{ForcePushUserIDs: []int64{owner.ID}}))
		assert.True(t, can(owner, pr))

		rule.CanPush = false
		require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, rule, git_model.WhitelistOptions{ForcePushUserIDs: []int64{owner.ID}}))
		assert.False(t, can(owner, pr))
	})
}

func TestGetLatestMergedPullRequestByHeadBranch(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	first := newStackPR(t, "master", "restack-head")
	second := newStackPR(t, "master", "restack-head")
	for _, pr := range []*issues_model.PullRequest{first, second} {
		pr.HasMerged = true
		_, err := db.GetEngine(db.DefaultContext).ID(pr.ID).Cols("has_merged").Update(pr)
		require.NoError(t, err)
	}

	got, err := issues_model.GetLatestMergedPullRequestByHeadBranch(db.DefaultContext, 1, "restack-head", "master")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, second.ID, got.ID)

	got, err = issues_model.GetLatestMergedPullRequestByHeadBranch(db.DefaultContext, 1, "restack-head", "other")
	require.NoError(t, err)
	assert.Nil(t, got)
}
