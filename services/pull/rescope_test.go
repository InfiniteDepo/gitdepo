// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"testing"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApprovalDismissed(t *testing.T) {
	owns := func(v bool) func() bool { return func() bool { return v } }
	notCalled := func() bool { t.Error("ownership checked outside code owners mode"); return true }
	for _, c := range []struct {
		name             string
		mode             string
		headMoved, stale bool
		ownsChangedFile  func() bool
		dismissed        bool
	}{
		{"diff: same diff after a push", git_model.DismissApprovalsDiffChanged, true, false, notCalled, false},
		{"diff: changed diff", git_model.DismissApprovalsDiffChanged, true, true, notCalled, true},
		{"diff: target moved", git_model.DismissApprovalsDiffChanged, false, true, notCalled, true},
		{"always: same diff after a push", git_model.DismissApprovalsAlways, true, false, notCalled, true},
		{"always: target moved, same diff", git_model.DismissApprovalsAlways, false, false, notCalled, false},
		{"always: target moved, changed diff", git_model.DismissApprovalsAlways, false, true, notCalled, true},
		{"code owners: same diff", git_model.DismissApprovalsCodeOwners, true, false, notCalled, false},
		{"code owners: owner of a changed file", git_model.DismissApprovalsCodeOwners, true, true, owns(true), true},
		{"code owners: owns no changed file", git_model.DismissApprovalsCodeOwners, true, true, owns(false), false},
		{"code owners: target moved", git_model.DismissApprovalsCodeOwners, false, true, owns(true), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.dismissed, approvalDismissed(c.mode, c.headMoved, c.stale, c.ownsChangedFile))
		})
	}
}

// When rules of several levels dismiss stale approvals, the strictest mode applies.
func TestBaseDismissMode(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 6}) // org3/repo3
	ctx := t.Context()

	dismiss, _, err := baseDismissMode(ctx, pr)
	require.NoError(t, err)
	assert.False(t, dismiss)

	for _, c := range []struct {
		rule *git_model.ProtectedBranch
		want string
	}{
		{&git_model.ProtectedBranch{RepoID: pr.BaseRepoID, RuleName: pr.BaseBranch, DismissStaleApprovalsMode: git_model.DismissApprovalsCodeOwners}, git_model.DismissApprovalsCodeOwners},
		{&git_model.ProtectedBranch{OrgID: 3, RuleName: "*", DismissStaleApprovalsMode: git_model.DismissApprovalsAlways}, git_model.DismissApprovalsAlways},
	} {
		c.rule.DismissStaleApprovals = true
		_, err := db.GetEngine(ctx).Insert(c.rule)
		require.NoError(t, err)
		dismiss, mode, err := baseDismissMode(ctx, pr)
		require.NoError(t, err)
		assert.True(t, dismiss)
		assert.Equal(t, c.want, mode)
	}
}

// "Always" dismisses every approval on a push to the source branch, except one made on the new head itself.
func TestDismissOnUpdateAlwaysKeepsApprovalOfNewHead(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 2})
	require.NoError(t, pr.LoadIssue(ctx))
	_, err := db.GetEngine(ctx).Insert(&git_model.ProtectedBranch{
		RepoID: pr.BaseRepoID, RuleName: pr.BaseBranch, DismissStaleApprovals: true, DismissStaleApprovalsMode: git_model.DismissApprovalsAlways,
	})
	require.NoError(t, err)
	const oldHead, newHead = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	approve := func(userID int64, commitID string) *issues_model.Review {
		r, err := issues_model.CreateReview(ctx, issues_model.CreateReviewOptions{
			Issue: pr.Issue, Reviewer: &user_model.User{ID: userID}, Type: issues_model.ReviewTypeApprove, CommitID: commitID,
		})
		require.NoError(t, err)
		return r
	}
	before := approve(4, oldHead)
	onHead := approve(5, newHead)

	dismissOnUpdate(ctx, &user_model.User{ID: 2}, pr, nil, "", newHead, nil, true, true)

	assert.True(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: before.ID}).Dismissed)
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: onHead.ID}).Dismissed)
}
