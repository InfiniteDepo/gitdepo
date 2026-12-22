// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package issues_test

import (
	"testing"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPullRequestVersion(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	doer := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	reviewer := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})

	version := func() int64 {
		t.Helper()
		return unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 2}).Version
	}
	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 2})
	require.NoError(t, pr.LoadIssue(ctx))
	require.NoError(t, pr.Issue.LoadRepo(ctx))
	issue := pr.Issue
	assert.EqualValues(t, 0, pr.Version)

	t.Run("claim", func(t *testing.T) {
		require.NoError(t, issues_model.ClaimPullRequestVersion(ctx, pr, 0))
		assert.EqualValues(t, 1, pr.Version)
		assert.EqualValues(t, 1, version())
		// a second request made on the same copy is refused and changes nothing
		require.ErrorIs(t, issues_model.ClaimPullRequestVersion(ctx, pr, 0), issues_model.ErrPullRequestVersionConflict)
		require.ErrorIs(t, issues_model.ClaimPullRequestVersion(ctx, pr, 2), issues_model.ErrPullRequestVersionConflict)
		assert.EqualValues(t, 1, version())
	})

	t.Run("release", func(t *testing.T) {
		v := version()
		require.NoError(t, issues_model.ClaimPullRequestVersion(ctx, pr, v))
		require.NoError(t, issues_model.ReleasePullRequestVersion(ctx, pr, v))
		assert.Equal(t, v, version(), "a refused request leaves the version as it was")
		require.NoError(t, issues_model.ClaimPullRequestVersion(ctx, pr, v), "so a retry with it goes through")

		// a change made after the claim keeps its version
		require.NoError(t, pr.BumpVersion(ctx))
		require.NoError(t, issues_model.ReleasePullRequestVersion(ctx, pr, v))
		assert.Equal(t, v+2, version())
	})

	t.Run("every change moves it on", func(t *testing.T) {
		before := version()
		oldTitle := issue.Title
		issue.Title = "a new title"
		require.NoError(t, issues_model.ChangeIssueTitle(ctx, issue, doer, oldTitle))
		assert.Equal(t, before+1, version())

		require.NoError(t, issues_model.ChangeIssueContent(ctx, issue, doer, "a new description", issue.ContentVersion))
		assert.Equal(t, before+2, version())

		_, err := issues_model.AddReviewRequest(ctx, issue, reviewer, doer)
		require.NoError(t, err)
		assert.Equal(t, before+3, version())
		_, err = issues_model.RemoveReviewRequest(ctx, issue, reviewer, doer)
		require.NoError(t, err)
		assert.Equal(t, before+4, version())

		_, err = issues_model.ChangeIssueStatus(ctx, issue, doer, true)
		require.NoError(t, err)
		assert.Equal(t, before+5, version())
		_, err = issues_model.ChangeIssueStatus(ctx, issue, doer, false)
		require.NoError(t, err)
		assert.Equal(t, before+6, version())

		require.NoError(t, pr.BumpVersion(ctx))
		assert.Equal(t, before+7, version())
	})

	t.Run("writing every column keeps it", func(t *testing.T) {
		before := version()
		stale := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 2})
		require.NoError(t, pr.BumpVersion(ctx))
		require.NoError(t, stale.Update(ctx))
		assert.Equal(t, before+1, version())
	})

	t.Run("an issue has none", func(t *testing.T) {
		plain := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 1})
		require.NoError(t, plain.LoadRepo(ctx))
		before := version()
		oldTitle := plain.Title
		plain.Title = "another title"
		require.NoError(t, issues_model.ChangeIssueTitle(ctx, plain, doer, oldTitle))
		assert.Equal(t, before, version())
	})
}
