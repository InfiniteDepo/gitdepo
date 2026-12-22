// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull_test

import (
	"testing"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	user_model "forgejo.org/models/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A rule that ignores bot approvals counts only approvals from humans, in the required approvals and approval rules.
func TestIgnoreBotApprovals(t *testing.T) {
	f := newApprovalFixture(t, rule("Writers", 2, 4))
	for _, id := range []int64{2, 4} {
		_, err := issues_model.CreateReview(t.Context(), issues_model.CreateReviewOptions{
			Issue: f.pr.Issue, Reviewer: &user_model.User{ID: id}, Type: issues_model.ReviewTypeApprove, Official: true,
		})
		require.NoError(t, err)
	}
	_, err := db.GetEngine(t.Context()).Exec("UPDATE `user` SET type = ? WHERE id = ?", user_model.UserTypeBot, 4)
	require.NoError(t, err)
	f.pb.RequiredApprovals = 2

	assert.EqualValues(t, 2, issues_model.GetGrantedApprovalsCount(t.Context(), f.pb, f.pr))
	assert.EqualValues(t, 2, f.status(t, "Writers").Granted)

	f.pb.IgnoreBotApprovals = true
	assert.EqualValues(t, 1, issues_model.GetGrantedApprovalsCount(t.Context(), f.pb, f.pr))
	assert.False(t, issues_model.HasEnoughApprovals(t.Context(), f.pb, f.pr))
	assert.EqualValues(t, 1, f.status(t, "Writers").Granted)
	approvers, err := issues_model.ValidReviewers(t.Context(), f.pb, f.pr, issues_model.ReviewTypeApprove)
	require.NoError(t, err)
	require.Len(t, approvers, 1)
	assert.EqualValues(t, 2, approvers[0].ID)

	// a bot's rejection still counts: only approvals are ignored
	rejecters, err := issues_model.ValidReviewers(t.Context(), f.pb, f.pr, issues_model.ReviewTypeReject)
	require.NoError(t, err)
	assert.Empty(t, rejecters)
	_, err = issues_model.CreateReview(t.Context(), issues_model.CreateReviewOptions{
		Issue: f.pr.Issue, Reviewer: &user_model.User{ID: 4}, Type: issues_model.ReviewTypeReject, Official: true,
	})
	require.NoError(t, err)
	rejecters, err = issues_model.ValidReviewers(t.Context(), f.pb, f.pr, issues_model.ReviewTypeReject)
	require.NoError(t, err)
	require.Len(t, rejecters, 1)
	assert.EqualValues(t, 4, rejecters[0].ID)
}

// A rule that dismisses stale approvals never counts them toward approval rules, code owners or an organization or
// project rule, whichever approvals it dismisses: code owners mode keeps a stale approval only for the plain required
// approvals of a repository rule (see GetGrantedApprovalsCount).
func TestDismissingRuleNeverCountsStaleApprovers(t *testing.T) {
	f := newApprovalFixture(t)
	f.review(t, 4, issues_model.ReviewTypeApprove, true)
	for _, mode := range []string{git_model.DismissApprovalsDiffChanged, git_model.DismissApprovalsAlways, git_model.DismissApprovalsCodeOwners} {
		for _, pb := range []*git_model.ProtectedBranch{{OrgID: 3}, {RepoID: f.pr.BaseRepoID}} {
			pb.DismissStaleApprovals, pb.DismissStaleApprovalsMode = true, mode
			approvers, err := issues_model.ValidReviewers(t.Context(), pb, f.pr, issues_model.ReviewTypeApprove)
			require.NoError(t, err)
			assert.Empty(t, approvers, "mode %q, org %d", mode, pb.OrgID)
		}
	}
	approvers, err := issues_model.ValidReviewers(t.Context(), &git_model.ProtectedBranch{RepoID: f.pr.BaseRepoID}, f.pr, issues_model.ReviewTypeApprove)
	require.NoError(t, err)
	assert.Len(t, approvers, 1, "a rule that keeps stale approvals counts them")
}
