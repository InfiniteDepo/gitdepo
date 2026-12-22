// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"testing"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// staleApprovalFixture returns pull request 6 (org3/repo3) with an official stale approval of user4, a writer.
func staleApprovalFixture(t *testing.T) *issues_model.PullRequest {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: 6})
	require.NoError(t, pr.LoadIssue(ctx))
	require.NoError(t, pr.LoadBaseRepo(ctx))
	_, err := db.GetEngine(ctx).Exec("DELETE FROM access WHERE user_id = 4 AND repo_id = ?", pr.BaseRepoID)
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).Insert(&access_model.Access{UserID: 4, RepoID: pr.BaseRepoID, Mode: perm.AccessModeWrite})
	require.NoError(t, err)
	_, err = issues_model.CreateReview(ctx, issues_model.CreateReviewOptions{
		Issue: pr.Issue, Reviewer: &user_model.User{ID: 4}, Type: issues_model.ReviewTypeApprove, Official: true, Stale: true,
	})
	require.NoError(t, err)
	return pr
}

// An organization rule in code owners mode decides for a repository rule that doesn't dismiss stale approvals: the
// kept approval counts only toward the required approvals, and stops counting when the organization rule switches mode.
func TestStaleApprovalsFollowOrgRuleMode(t *testing.T) {
	pr := staleApprovalFixture(t)
	ctx := t.Context()
	org := &git_model.ProtectedBranch{OrgID: 3, RuleName: "*", DismissStaleApprovals: true, DismissStaleApprovalsMode: git_model.DismissApprovalsCodeOwners}
	_, err := db.GetEngine(ctx).Insert(org)
	require.NoError(t, err)
	repo := &git_model.ProtectedBranch{RepoID: pr.BaseRepoID, RuleName: pr.BaseBranch, RequiredApprovals: 1}
	require.NoError(t, git_model.UpdateProtectBranch(ctx, pr.BaseRepo, repo, git_model.WhitelistOptions{}))
	require.NoError(t, git_model.SetApprovalRules(ctx, pr.BaseRepo, repo.ID, []*git_model.ApprovalRule{{Name: "src", RequiredCount: 1, UserIDs: []int64{4}}}))

	approvers, err := issues_model.ValidReviewers(ctx, repo, pr, issues_model.ReviewTypeApprove)
	require.NoError(t, err)
	assert.Empty(t, approvers, "a stale approval never counts toward approval rules")
	assert.EqualValues(t, 1, issues_model.GetGrantedApprovalsCount(ctx, repo, pr))

	org.DismissStaleApprovalsMode = git_model.DismissApprovalsDiffChanged
	_, err = db.GetEngine(ctx).ID(org.ID).Cols("dismiss_stale_approvals_mode").Update(org)
	require.NoError(t, err)
	assert.EqualValues(t, 0, issues_model.GetGrantedApprovalsCount(ctx, repo, pr))
}

// A repository rule in code owners mode decides for an organization rule that doesn't dismiss stale approvals.
func TestStaleApprovalsFollowRepoRuleMode(t *testing.T) {
	pr := staleApprovalFixture(t)
	ctx := t.Context()
	repo := &git_model.ProtectedBranch{RepoID: pr.BaseRepoID, RuleName: pr.BaseBranch, DismissStaleApprovals: true, DismissStaleApprovalsMode: git_model.DismissApprovalsCodeOwners}
	require.NoError(t, git_model.UpdateProtectBranch(ctx, pr.BaseRepo, repo, git_model.WhitelistOptions{}))
	org := &git_model.ProtectedBranch{OrgID: 3, RuleName: "*", RequiredApprovals: 1}
	_, err := db.GetEngine(ctx).Insert(org)
	require.NoError(t, err)
	org.Repo = pr.BaseRepo
	assert.EqualValues(t, 0, issues_model.GetGrantedApprovalsCount(ctx, org, pr))
}
