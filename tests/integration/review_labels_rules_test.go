// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	api "forgejo.org/modules/structs"
	app_context "forgejo.org/services/context"
	pull_service "forgejo.org/services/pull"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Review labels in a public organization repository: who may dismiss organization label votes, voters blocked by
// the organization's 2FA requirement, votes under the dismiss stale approvals modes and after pushes, the commit a
// vote is given for, voters shown to restricted tokens, name and list limits, and submitting a pending review.
func TestReviewLabelsRules(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		owner := loginUser(t, "user2")
		token := getTokenForLoggedInUser(t, owner, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteUser)
		adminToken := getUserToken(t, "user1", auth_model.AccessTokenScopeAll)
		tokenOf := func(name string) string {
			return getTokenForLoggedInUser(t, loginUser(t, name), auth_model.AccessTokenScopeWriteRepository)
		}
		repoAdmin, writer, listed := tokenOf("user4"), tokenOf("user5"), tokenOf("user8")
		call := func(token, method, path string, body any, status int) *httptest.ResponseRecorder {
			t.Helper()
			req := NewRequestWithJSON(t, method, path, body)
			if token != "" {
				req.AddTokenAuth(token)
			}
			return MakeRequest(t, req, status)
		}
		repoAPI := "/api/v1/repos/org3/rlr"

		var created api.Repository
		DecodeJSON(t, call(token, "POST", "/api/v1/orgs/org3/repos", &api.CreateRepoOption{Name: "rlr", AutoInit: true, Readme: "Default"}, http.StatusCreated), &created)
		require.False(t, created.Private)
		base := created.DefaultBranch
		admin, write := "admin", "write"
		call(token, "PUT", repoAPI+"/collaborators/user4", &api.AddCollaboratorOption{Permission: &admin}, http.StatusNoContent)
		call(token, "PUT", repoAPI+"/collaborators/user5", &api.AddCollaboratorOption{Permission: &write}, http.StatusNoContent)

		dir := t.TempDir()
		v := *u
		v.Path = "org3/rlr.git"
		v.User = url.UserPassword("user2", userPassword)
		doGitClone(dir, &v)(t)
		doGitCreateBranch(dir, "feature")(t)
		doGitAddSomeCommits(dir, "feature")(t)
		_, err := gitPush(t, dir, "origin", "feature")
		require.NoError(t, err)
		firstHead, _, gitErr := git.NewCommand(git.DefaultContext, "rev-parse", "HEAD").RunStdString(&git.RunOpts{Dir: dir})
		require.NoError(t, gitErr)
		firstHead = strings.TrimSpace(firstHead)
		call(token, "POST", repoAPI+"/pulls", &api.CreatePullRequestOption{Head: "feature", Base: base, Title: "feature"}, http.StatusCreated)

		repo, err := repo_model.GetRepositoryByOwnerAndName(db.DefaultContext, "org3", "rlr")
		require.NoError(t, err)
		settled := func() {
			t.Helper()
			require.Eventually(t, func() bool {
				pr, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 1)
				return err == nil && pr.Status != issues_model.PullRequestStatusChecking && !pullTaskRunning()
			}, 15*time.Second, 50*time.Millisecond)
		}
		push := func(args ...string) {
			t.Helper()
			_, err := gitPush(t, dir, args...)
			require.NoError(t, err)
			settled()
		}
		settled()

		var orgLabel api.ReviewLabel
		DecodeJSON(t, call(token, "POST", "/api/v1/orgs/org3/review_labels", &api.ReviewLabelOption{
			Name: "OrgSec", MinValue: -1, MaxValue: 1, Veto: true, Voters: []*api.ReviewLabelVoters{{Value: 1, Usernames: []string{"user8"}}},
		}, http.StatusCreated), &orgLabel)
		t.Cleanup(func() {
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/orgs/org3/review_labels/%d", orgLabel.ID)).AddTokenAuth(token), http.StatusNoContent)
		})
		call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "RepoOnly", MaxValue: 1}, http.StatusCreated)
		call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "Reset", MaxValue: 1, ResetOnPush: true}, http.StatusCreated)
		call(token, "POST", repoAPI+"/branch_protections", &api.CreateBranchProtectionOption{RuleName: base, ReviewLabelRequirements: []*api.ReviewLabelRequirement{
			{Label: "OrgSec", MinValue: 1},
		}}, http.StatusCreated)
		requireLabels := func(reqs ...*api.ReviewLabelRequirement) {
			t.Helper()
			call(token, "PATCH", repoAPI+"/branch_protections/"+base, &api.EditBranchProtectionOption{ReviewLabelRequirements: reqs}, http.StatusOK)
		}

		labelVetoes := func() []string {
			t.Helper()
			var check api.PullMergeCheck
			DecodeJSON(t, call(adminToken, "GET", repoAPI+"/pulls/1/merge-check", nil, http.StatusOK), &check)
			msgs := []string{}
			for _, v := range check.Vetoes {
				if v.Check == "review_labels" {
					msgs = append(msgs, v.Message)
				}
			}
			return msgs
		}
		vote := func(token string, value int, label string) api.PullReview {
			t.Helper()
			var review api.PullReview
			DecodeJSON(t, call(token, "POST", repoAPI+"/pulls/1/reviews", &api.CreatePullReviewOptions{
				Event: api.ReviewStateComment, Labels: []*api.ReviewLabelVote{{Label: label, Value: value}},
			}, http.StatusOK), &review)
			return review
		}
		dismissals := func(id int64) string { return fmt.Sprintf("%s/pulls/1/reviews/%d/dismissals", repoAPI, id) }
		needsOrgSec := `The review label "OrgSec" needs a vote of +1`
		vetoed := `The review label "OrgSec" has a veto`

		t.Run("only an organization owner dismisses a review with organization label votes", func(t *testing.T) {
			veto := vote(writer, -1, "OrgSec")
			assert.Equal(t, []string{vetoed}, labelVetoes())

			call(repoAdmin, "POST", dismissals(veto.ID), &api.DismissPullReviewOptions{Message: "no"}, http.StatusForbidden)
			assert.Equal(t, []string{vetoed}, labelVetoes(), "the API refused the repository admin")

			session := loginUser(t, "user4")
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org3/rlr/issues/dismiss_review", map[string]string{
				"review_id": fmt.Sprint(veto.ID), "message": "no",
			}), http.StatusSeeOther)
			assert.Equal(t, []string{vetoed}, labelVetoes(), "the web refused the repository admin")
			flash := session.GetCookie(app_context.CookieNameFlash)
			require.NotNil(t, flash)
			assert.Contains(t, flash.Value, "error")

			call(token, "POST", dismissals(veto.ID), &api.DismissPullReviewOptions{Message: "absent"}, http.StatusOK)
			assert.Equal(t, []string{needsOrgSec}, labelVetoes())
			undismiss := fmt.Sprintf("%s/pulls/1/reviews/%d/undismissals", repoAPI, veto.ID)
			call(repoAdmin, "POST", undismiss, nil, http.StatusForbidden)
			assert.Equal(t, []string{needsOrgSec}, labelVetoes(), "the repository admin can't restore the veto either")

			// the Bitbucket API's un-approve dismisses the doer's own reviews: a reviewer may take back their own votes
			own := vote(writer, -1, "OrgSec")
			user5, err := user_model.GetUserByName(db.DefaultContext, "user5")
			require.NoError(t, err)
			_, err = pull_service.DismissReview(db.DefaultContext, own.ID, repo.ID, "", user5, true, true)
			require.NoError(t, err)
			assert.Equal(t, []string{needsOrgSec}, labelVetoes())

			repoVote := vote(writer, 1, "RepoOnly")
			call(repoAdmin, "POST", dismissals(repoVote.ID), &api.DismissPullReviewOptions{Message: "ok"}, http.StatusOK)
		})

		t.Run("a voter blocked by the organization's 2FA requirement doesn't count", func(t *testing.T) {
			vote(listed, 1, "OrgSec")
			assert.Empty(t, labelVetoes())

			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE `user` SET require_two_factor = ? WHERE id = 3", true)
			require.NoError(t, err)
			defer func() {
				_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE `user` SET require_two_factor = ? WHERE id = 3", false)
				require.NoError(t, err)
			}()
			assert.Equal(t, []string{needsOrgSec}, labelVetoes(), "user8 has no second factor")
			call(listed, "POST", repoAPI+"/pulls/1/reviews", &api.CreatePullReviewOptions{
				Event: api.ReviewStateComment, Labels: []*api.ReviewLabelVote{{Label: "OrgSec", Value: 1}},
			}, http.StatusForbidden)
		})

		t.Run("a vote is given for the head of the pull request", func(t *testing.T) {
			call(writer, "POST", repoAPI+"/pulls/1/reviews", &api.CreatePullReviewOptions{
				Event: api.ReviewStateComment, CommitID: created.DefaultBranch, Labels: []*api.ReviewLabelVote{{Label: "RepoOnly", Value: 1}},
			}, http.StatusUnprocessableEntity)
			baseCommit, _, err := git.NewCommand(git.DefaultContext, "rev-parse").AddDynamicArguments("origin/" + base).RunStdString(&git.RunOpts{Dir: dir})
			require.NoError(t, err)
			call(writer, "POST", repoAPI+"/pulls/1/reviews", &api.CreatePullReviewOptions{
				Event: api.ReviewStateComment, CommitID: strings.TrimSpace(baseCommit), Labels: []*api.ReviewLabelVote{{Label: "RepoOnly", Value: 1}},
			}, http.StatusUnprocessableEntity)
			call(writer, "POST", repoAPI+"/pulls/1/reviews", &api.CreatePullReviewOptions{
				Event: api.ReviewStateComment, CommitID: firstHead, Labels: []*api.ReviewLabelVote{{Label: "RepoOnly", Value: 1}},
			}, http.StatusOK)
		})

		t.Run("a pending review votes when it is submitted", func(t *testing.T) {
			var pending api.PullReview
			DecodeJSON(t, call(writer, "POST", repoAPI+"/pulls/1/reviews", &api.CreatePullReviewOptions{Body: "draft"}, http.StatusOK), &pending)
			var submitted api.PullReview
			DecodeJSON(t, call(writer, "POST", fmt.Sprintf("%s/pulls/1/reviews/%d", repoAPI, pending.ID), &api.SubmitPullReviewOptions{
				Event: api.ReviewStateComment, Labels: []*api.ReviewLabelVote{{Label: "OrgSec", Value: -1}},
			}, http.StatusOK), &submitted)
			require.Len(t, submitted.Labels, 1)
			assert.Equal(t, []string{vetoed}, labelVetoes())
			call(token, "POST", dismissals(submitted.ID), &api.DismissPullReviewOptions{Message: "x"}, http.StatusOK)
		})

		t.Run("votes follow the dismiss stale approvals mode diff", func(t *testing.T) {
			yes, diff := true, "" // "" is the diff mode
			call(token, "PATCH", repoAPI+"/branch_protections/"+base, &api.EditBranchProtectionOption{DismissStaleApprovals: &yes, DismissStaleApprovalsMode: &diff}, http.StatusOK)
			vote(listed, 1, "OrgSec")
			assert.Empty(t, labelVetoes())
			doGitAddSomeCommits(dir, "feature")(t)
			push("origin", "feature")
			assert.Equal(t, []string{needsOrgSec}, labelVetoes(), "the diff changed since the vote")
			no := false
			call(token, "PATCH", repoAPI+"/branch_protections/"+base, &api.EditBranchProtectionOption{DismissStaleApprovals: &no}, http.StatusOK)
			assert.Equal(t, []string{needsOrgSec}, labelVetoes(), "a stale vote stays stale")
		})

		t.Run("a vote that reset on push never counts again", func(t *testing.T) {
			requireLabels(&api.ReviewLabelRequirement{Label: "Reset", MinValue: 1})
			vote(writer, 1, "Reset")
			assert.Empty(t, labelVetoes())
			head, _, err := git.NewCommand(git.DefaultContext, "rev-parse", "HEAD").RunStdString(&git.RunOpts{Dir: dir})
			require.NoError(t, err)
			doGitAddSomeCommits(dir, "feature")(t)
			push("origin", "feature")
			needsReset := []string{`The review label "Reset" needs a vote of +1`}
			assert.Equal(t, needsReset, labelVetoes())
			push("--force", "origin", strings.TrimSpace(head)+":refs/heads/feature")
			assert.Equal(t, needsReset, labelVetoes(), "the head is the voted commit again")
		})

		t.Run("restricted tokens see no voters of organization labels", func(t *testing.T) {
			publicOnly := getTokenForLoggedInUser(t, owner, auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeReadOrganization, auth_model.AccessTokenScopeReadRepository)
			var labels []*api.ReviewLabel
			DecodeJSON(t, call(token, "GET", "/api/v1/orgs/org3/review_labels", nil, http.StatusOK), &labels)
			require.Len(t, labels, 1)
			assert.NotEmpty(t, labels[0].Voters)
			DecodeJSON(t, call(publicOnly, "GET", "/api/v1/orgs/org3/review_labels", nil, http.StatusOK), &labels)
			require.Len(t, labels, 1)
			assert.Empty(t, labels[0].Voters)
			DecodeJSON(t, call(publicOnly, "GET", repoAPI+"/review_labels", nil, http.StatusOK), &labels)
			for _, l := range labels {
				if l.Name == "OrgSec" {
					assert.Empty(t, l.Voters)
				}
			}
		})

		t.Run("names have no control or bidi characters and fit after lowering, lists are capped", func(t *testing.T) {
			call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "A\u202eB", MaxValue: 1}, http.StatusUnprocessableEntity)
			call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "A\u0085B", MaxValue: 1}, http.StatusUnprocessableEntity)
			call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: strings.Repeat("Ⱥ", 127), MaxValue: 1}, http.StatusUnprocessableEntity)
			many := make([]string, issues_model.MaxReviewLabelVoters+1)
			for i := range many {
				many[i] = "user5"
			}
			call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "Many", MaxValue: 1, Voters: []*api.ReviewLabelVoters{{Value: 1, Usernames: many}}}, http.StatusUnprocessableEntity)
			call(token, "PATCH", repoAPI+"/branch_protections/"+base, &api.EditBranchProtectionOption{ReviewLabelRequirements: []*api.ReviewLabelRequirement{{Label: "A\u2066B", MinValue: 1}}}, http.StatusUnprocessableEntity)
		})
	})
}

// Hardening of review label vetoes: a veto stays through pushes under any dismiss rule and through lower access of
// its voter, a repository admin may dismiss approvals of a reviewer whose organization votes no longer count, and the
// review form offers votes only on the head.
func TestReviewLabelsVetoHardening(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		owner := loginUser(t, "user2")
		token := getTokenForLoggedInUser(t, owner, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteUser)
		adminToken := getUserToken(t, "user1", auth_model.AccessTokenScopeAll)
		tokenOf := func(name string) string {
			return getTokenForLoggedInUser(t, loginUser(t, name), auth_model.AccessTokenScopeWriteRepository)
		}
		repoAdmin, writer, vetoer, member := tokenOf("user4"), tokenOf("user5"), tokenOf("user8"), tokenOf("user10")
		call := func(token, method, path string, body any, status int) *httptest.ResponseRecorder {
			t.Helper()
			return MakeRequest(t, NewRequestWithJSON(t, method, path, body).AddTokenAuth(token), status)
		}
		repoAPI := "/api/v1/repos/org3/rlv"
		var created api.Repository
		DecodeJSON(t, call(token, "POST", "/api/v1/orgs/org3/repos", &api.CreateRepoOption{Name: "rlv", AutoInit: true, Readme: "Default"}, http.StatusCreated), &created)
		base := created.DefaultBranch
		admin, write, read := "admin", "write", "read"
		call(token, "PUT", repoAPI+"/collaborators/user4", &api.AddCollaboratorOption{Permission: &admin}, http.StatusNoContent)
		call(token, "PUT", repoAPI+"/collaborators/user5", &api.AddCollaboratorOption{Permission: &write}, http.StatusNoContent)
		call(token, "PUT", repoAPI+"/collaborators/user8", &api.AddCollaboratorOption{Permission: &write}, http.StatusNoContent)
		var team api.Team
		DecodeJSON(t, call(token, "POST", "/api/v1/orgs/org3/teams", &api.CreateTeamOption{
			Name: "rlv-voters", Permission: "write", UnitsMap: map[string]string{"repo.code": "write", "repo.pulls": "write"},
		}, http.StatusCreated), &team)
		teamMember := fmt.Sprintf("/api/v1/teams/%d/members/user10", team.ID)
		teamRepo := fmt.Sprintf("/api/v1/teams/%d/repos/org3/rlv", team.ID)
		call(token, "PUT", teamMember, nil, http.StatusNoContent)
		call(token, "PUT", teamRepo, nil, http.StatusNoContent)

		dir := t.TempDir()
		v := *u
		v.Path = "org3/rlv.git"
		v.User = url.UserPassword("user2", userPassword)
		doGitClone(dir, &v)(t)
		doGitCreateBranch(dir, "feature")(t)
		doGitAddSomeCommits(dir, "feature")(t)
		_, err := gitPush(t, dir, "origin", "feature")
		require.NoError(t, err)
		firstHead, _, gitErr := git.NewCommand(git.DefaultContext, "rev-parse", "HEAD").RunStdString(&git.RunOpts{Dir: dir})
		require.NoError(t, gitErr)
		call(token, "POST", repoAPI+"/pulls", &api.CreatePullRequestOption{Head: "feature", Base: base, Title: "feature"}, http.StatusCreated)
		repo, err := repo_model.GetRepositoryByOwnerAndName(db.DefaultContext, "org3", "rlv")
		require.NoError(t, err)
		settled := func() {
			t.Helper()
			require.Eventually(t, func() bool {
				pr, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 1)
				return err == nil && pr.Status != issues_model.PullRequestStatusChecking && !pullTaskRunning()
			}, 15*time.Second, 50*time.Millisecond)
		}
		settled()

		var label api.ReviewLabel
		DecodeJSON(t, call(token, "POST", "/api/v1/orgs/org3/review_labels", &api.ReviewLabelOption{Name: "OrgVeto", MinValue: -1, MaxValue: 1, Veto: true}, http.StatusCreated), &label)
		t.Cleanup(func() {
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/orgs/org3/review_labels/%d", label.ID)).AddTokenAuth(token), http.StatusNoContent)
		})
		call(token, "POST", "/api/v1/orgs/org3/branch_protections", &api.CreateOrgBranchProtectionOption{
			CreateBranchProtectionOption: api.CreateBranchProtectionOption{RuleName: base, ReviewLabelRequirements: []*api.ReviewLabelRequirement{{Label: "OrgVeto", MinValue: 1}}},
			ApplyToSelectedRepos:         true, Repos: []string{"rlv"},
		}, http.StatusCreated)
		t.Cleanup(func() {
			MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/orgs/org3/branch_protections/"+base).AddTokenAuth(token), http.StatusNoContent)
		})

		labelVetoes := func() []string {
			t.Helper()
			var check api.PullMergeCheck
			DecodeJSON(t, call(adminToken, "GET", repoAPI+"/pulls/1/merge-check", nil, http.StatusOK), &check)
			msgs := []string{}
			for _, v := range check.Vetoes {
				if v.Check == "review_labels" {
					msgs = append(msgs, v.Message)
				}
			}
			return msgs
		}
		review := func(token string, event api.ReviewStateType, votes ...*api.ReviewLabelVote) api.PullReview {
			t.Helper()
			var r api.PullReview
			DecodeJSON(t, call(token, "POST", repoAPI+"/pulls/1/reviews", &api.CreatePullReviewOptions{Event: event, Labels: votes}, http.StatusOK), &r)
			return r
		}
		vote := func(token string, value int) api.PullReview {
			t.Helper()
			return review(token, api.ReviewStateComment, &api.ReviewLabelVote{Label: "OrgVeto", Value: value})
		}
		dismiss := func(token string, id int64, status int) {
			t.Helper()
			call(token, "POST", fmt.Sprintf("%s/pulls/1/reviews/%d/dismissals", repoAPI, id), &api.DismissPullReviewOptions{Message: "x", Priors: true}, status)
		}
		setUser := func(id int64, col string, value bool) {
			t.Helper()
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE `user` SET "+col+" = ? WHERE id = ?", value, id)
			require.NoError(t, err)
		}
		vetoed := []string{`The review label "OrgVeto" has a veto`}
		needsVote := []string{`The review label "OrgVeto" needs a vote of +1`}

		t.Run("hardening: a repository dismiss rule leaves vetoes alone", func(t *testing.T) {
			veto := vote(vetoer, -1)
			vote(writer, 1)
			assert.Equal(t, vetoed, labelVetoes())
			yes, diff, always := true, "", "always"
			call(repoAdmin, "POST", repoAPI+"/branch_protections", &api.CreateBranchProtectionOption{RuleName: base, DismissStaleApprovals: true, DismissStaleApprovalsMode: diff}, http.StatusCreated)
			doGitAddSomeCommits(dir, "feature")(t)
			_, err := gitPush(t, dir, "origin", "feature")
			require.NoError(t, err)
			settled()
			assert.Equal(t, vetoed, labelVetoes())
			plus := vote(repoAdmin, 1) // without the veto this vote would allow the merge
			call(writer, "POST", repoAPI+"/pulls/1/merge", map[string]string{"Do": "merge"}, http.StatusMethodNotAllowed)
			call(repoAdmin, "PATCH", repoAPI+"/branch_protections/"+base, &api.EditBranchProtectionOption{DismissStaleApprovals: &yes, DismissStaleApprovalsMode: &always}, http.StatusOK)
			assert.Equal(t, vetoed, labelVetoes(), "dismissing always")

			dismiss(token, veto.ID, http.StatusOK)
			dismiss(repoAdmin, plus.ID, http.StatusOK)
			assert.Equal(t, needsVote, labelVetoes(), "the positive vote of before the push went stale")
			approval := review(writer, api.ReviewStateApproved)
			dismiss(repoAdmin, approval.ID, http.StatusOK) // the earlier organization vote is stale
			call(repoAdmin, "DELETE", repoAPI+"/branch_protections/"+base, nil, http.StatusNoContent)
		})

		t.Run("hardening: a taken back organization vote doesn't hold up a dismissal", func(t *testing.T) {
			vote(writer, 1)
			vote(writer, 0)
			approval := review(writer, api.ReviewStateApproved)
			dismiss(repoAdmin, approval.ID, http.StatusOK)
		})

		t.Run("hardening: a veto outlives lower access of its voter", func(t *testing.T) {
			veto := vote(writer, -1)
			call(token, "PUT", repoAPI+"/collaborators/user5", &api.AddCollaboratorOption{Permission: &read}, http.StatusNoContent)
			assert.Equal(t, vetoed, labelVetoes(), "read access")
			call(token, "DELETE", repoAPI+"/collaborators/user5", nil, http.StatusNoContent)
			assert.Equal(t, vetoed, labelVetoes(), "no longer a collaborator")
			dismiss(token, veto.ID, http.StatusOK)

			veto = vote(member, -1)
			call(token, "DELETE", teamRepo, nil, http.StatusNoContent)
			assert.Equal(t, vetoed, labelVetoes(), "team removed from the repository")
			call(token, "PUT", teamRepo, nil, http.StatusNoContent)
			call(token, "DELETE", teamMember, nil, http.StatusNoContent)
			assert.Equal(t, vetoed, labelVetoes(), "voter removed from the team")
			dismiss(token, veto.ID, http.StatusOK)
			assert.Equal(t, needsVote, labelVetoes())
		})

		t.Run("hardening: a veto ends with its voter's account", func(t *testing.T) {
			vote(vetoer, -1)
			assert.Equal(t, vetoed, labelVetoes())
			setUser(8, "is_active", false)
			assert.Equal(t, needsVote, labelVetoes(), "deactivated")
			setUser(8, "is_active", true)
			setUser(8, "prohibit_login", true)
			assert.Equal(t, needsVote, labelVetoes(), "prohibited from login")
			setUser(8, "prohibit_login", false)
		})

		t.Run("hardening: the review form offers votes on the head only", func(t *testing.T) {
			session := loginUser(t, "user4")
			body := session.MakeRequest(t, NewRequest(t, "GET", "/org3/rlv/pulls/1/files"), http.StatusOK).Body.String()
			assert.Contains(t, body, `name="label_votes"`)
			body = session.MakeRequest(t, NewRequest(t, "GET", "/org3/rlv/pulls/1/files/"+strings.TrimSpace(firstHead)), http.StatusOK).Body.String()
			assert.NotContains(t, body, `name="label_votes"`)
			assert.Contains(t, body, "Review label votes are given on the latest commit")
		})
	})
}
