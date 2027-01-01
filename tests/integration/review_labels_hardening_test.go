// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/queue"
	api "forgejo.org/modules/structs"
	pull_service "forgejo.org/services/pull"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Review labels in an organization repository: who still counts (write access, team membership, deactivation), deleted
// and dismissed reviews, value range changes, pushers and the dismiss mode "always", organization rules, a missing pull
// ref, transfers, voter visibility, query counts, the web merge and auto merge.
func TestReviewLabelsHardening(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		owner := loginUser(t, "user2")
		token := getTokenForLoggedInUser(t, owner, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteUser)
		tokenOf := func(name string) string {
			return getTokenForLoggedInUser(t, loginUser(t, name), auth_model.AccessTokenScopeWriteRepository)
		}
		writer, reader, member := tokenOf("user4"), tokenOf("user5"), tokenOf("user8")
		call := func(token, method, path string, body any, status int) *httptest.ResponseRecorder {
			t.Helper()
			req := NewRequestWithJSON(t, method, path, body)
			if token != "" {
				req.AddTokenAuth(token)
			}
			return MakeRequest(t, req, status)
		}
		repoAPI := "/api/v1/repos/org3/rlh"
		outer := t

		var created api.Repository
		DecodeJSON(t, call(token, "POST", "/api/v1/orgs/org3/repos", &api.CreateRepoOption{Name: "rlh", AutoInit: true, Readme: "Default"}, http.StatusCreated), &created)
		base := created.DefaultBranch
		write, read := "write", "read"
		call(token, "PUT", repoAPI+"/collaborators/user4", &api.AddCollaboratorOption{Permission: &write}, http.StatusNoContent)
		call(token, "PUT", repoAPI+"/collaborators/user5", &api.AddCollaboratorOption{Permission: &read}, http.StatusNoContent)
		var team api.Team
		DecodeJSON(t, call(token, "POST", "/api/v1/orgs/org3/teams", &api.CreateTeamOption{
			Name: "rlh-voters", Permission: "write", UnitsMap: map[string]string{"repo.code": "write", "repo.pulls": "write"},
		}, http.StatusCreated), &team)
		call(token, "PUT", fmt.Sprintf("/api/v1/teams/%d/members/user8", team.ID), nil, http.StatusNoContent)
		call(token, "PUT", fmt.Sprintf("/api/v1/teams/%d/repos/org3/rlh", team.ID), nil, http.StatusNoContent)

		dir := t.TempDir()
		v := *u
		v.Path = "org3/rlh.git"
		v.User = url.UserPassword("user2", userPassword)
		doGitClone(dir, &v)(t)
		doGitCreateBranch(dir, "feature")(t)
		doGitAddSomeCommits(dir, "feature")(t)
		_, err := gitPush(t, dir, "origin", "feature")
		require.NoError(t, err)
		call(token, "POST", repoAPI+"/pulls", &api.CreatePullRequestOption{Head: "feature", Base: base, Title: "feature"}, http.StatusCreated)

		repo, err := repo_model.GetRepositoryByOwnerAndName(db.DefaultContext, "org3", "rlh")
		require.NoError(t, err)
		settled := func(index int64) {
			t.Helper()
			require.Eventually(t, func() bool {
				pr, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, index)
				return err == nil && pr.Status != issues_model.PullRequestStatusChecking && !pullTaskRunning()
			}, 15*time.Second, 50*time.Millisecond)
		}
		settled(1)

		var verified, teamLabel api.ReviewLabel
		DecodeJSON(t, call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "Verified", MinValue: -2, MaxValue: 2, Veto: true}, http.StatusCreated), &verified)
		DecodeJSON(t, call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{
			Name: "Team", MaxValue: 1, Voters: []*api.ReviewLabelVoters{{Value: 1, Teams: []string{"rlh-voters"}}},
		}, http.StatusCreated), &teamLabel)
		call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "Docs", MaxValue: 1}, http.StatusCreated)
		call(token, "POST", repoAPI+"/branch_protections", &api.CreateBranchProtectionOption{RuleName: base, ReviewLabelRequirements: []*api.ReviewLabelRequirement{
			{Label: "Verified", MinValue: 1}, {Label: "Team", MinValue: 1}, {Label: "Docs", MinValue: 1, PathPatterns: "docs/**"},
		}}, http.StatusCreated)
		editRule := func(opt *api.EditBranchProtectionOption) {
			t.Helper()
			call(token, "PATCH", repoAPI+"/branch_protections/"+base, opt, http.StatusOK)
		}

		labelVetoes := func(index int64) []string {
			t.Helper()
			var check api.PullMergeCheck
			DecodeJSON(t, call(token, "GET", fmt.Sprintf("%s/pulls/%d/merge-check", repoAPI, index), nil, http.StatusOK), &check)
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
		needsVerified := `The review label "Verified" needs a vote of +1`
		needsTeam := `The review label "Team" needs a vote of +1`

		t.Run("a path condition that doesn't match requires nothing", func(t *testing.T) {
			assert.Equal(t, []string{needsVerified, needsTeam}, labelVetoes(1), "the docs/** requirement doesn't apply")
		})

		t.Run("a positive vote stops counting when its voter loses write access, team membership or their account", func(t *testing.T) {
			vote(writer, 1, "Verified")
			vote(member, 1, "Team")
			assert.Empty(t, labelVetoes(1))

			call(token, "PUT", repoAPI+"/collaborators/user4", &api.AddCollaboratorOption{Permission: &read}, http.StatusNoContent)
			assert.Equal(t, []string{needsVerified}, labelVetoes(1))
			call(token, "PUT", repoAPI+"/collaborators/user4", &api.AddCollaboratorOption{Permission: &write}, http.StatusNoContent)
			assert.Empty(t, labelVetoes(1))

			call(token, "DELETE", fmt.Sprintf("/api/v1/teams/%d/members/user8", team.ID), nil, http.StatusNoContent)
			assert.Equal(t, []string{needsTeam}, labelVetoes(1))
			call(token, "PUT", fmt.Sprintf("/api/v1/teams/%d/members/user8", team.ID), nil, http.StatusNoContent)
			assert.Empty(t, labelVetoes(1))

			user4 := &user_model.User{ID: 4, IsActive: false}
			require.NoError(t, user_model.UpdateUserCols(db.DefaultContext, user4, "is_active"))
			assert.Equal(t, []string{needsVerified}, labelVetoes(1))
			user4.IsActive = true
			require.NoError(t, user_model.UpdateUserCols(db.DefaultContext, user4, "is_active"))
			assert.Empty(t, labelVetoes(1))
		})

		t.Run("deleting a review brings back the earlier vote, dismissing one clears its votes", func(t *testing.T) {
			veto := vote(writer, -2, "Verified")
			assert.Equal(t, []string{`The review label "Verified" has a veto`}, labelVetoes(1))
			call(writer, "DELETE", fmt.Sprintf("%s/pulls/1/reviews/%d", repoAPI, veto.ID), nil, http.StatusNoContent)
			assert.Empty(t, labelVetoes(1), "user4's +1 counts again")

			veto = vote(member, -2, "Verified")
			assert.Equal(t, []string{`The review label "Verified" has a veto`}, labelVetoes(1))
			call(writer, "POST", fmt.Sprintf("%s/pulls/1/reviews/%d/dismissals", repoAPI, veto.ID), &api.DismissPullReviewOptions{Message: "absent"}, http.StatusForbidden)
			call(token, "POST", fmt.Sprintf("%s/pulls/1/reviews/%d/dismissals", repoAPI, veto.ID), &api.DismissPullReviewOptions{Message: "absent"}, http.StatusOK)
			assert.Empty(t, labelVetoes(1), "the dismissed veto doesn't count")
		})

		t.Run("votes outside a changed range: above the maximum don't count, below the minimum are the veto", func(t *testing.T) {
			vote(writer, 2, "Verified")
			assert.Empty(t, labelVetoes(1))
			narrow := &api.ReviewLabelOption{Name: "Verified", MinValue: -1, MaxValue: 1, Veto: true}
			call(token, "PUT", fmt.Sprintf("%s/review_labels/%d", repoAPI, verified.ID), narrow, http.StatusOK)
			assert.Equal(t, []string{needsVerified}, labelVetoes(1))
			wide := &api.ReviewLabelOption{Name: "Verified", MinValue: -2, MaxValue: 2, Veto: true}
			call(token, "PUT", fmt.Sprintf("%s/review_labels/%d", repoAPI, verified.ID), wide, http.StatusOK)
			assert.Empty(t, labelVetoes(1))

			vote(member, -2, "Verified")
			call(token, "PUT", fmt.Sprintf("%s/review_labels/%d", repoAPI, verified.ID), narrow, http.StatusOK)
			assert.Equal(t, []string{`The review label "Verified" has a veto`}, labelVetoes(1))
			vote(member, 0, "Verified")
			assert.Equal(t, []string{needsVerified}, labelVetoes(1), "user4's +2 is above the maximum")
			vote(writer, 1, "Verified")
			assert.Empty(t, labelVetoes(1))
		})

		t.Run("the web merge is refused while a veto stands", func(t *testing.T) {
			vote(member, -1, "Verified")
			resp := testPullMergeForm(t, owner, http.StatusBadRequest, "org3", "rlh", "1", optionsPullMerge{"do": "merge"})
			assert.Contains(t, resp.Body.String(), "not ready")
			pr, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 1)
			require.NoError(t, err)
			assert.False(t, pr.HasMerged)
			vote(member, 0, "Verified")
		})

		t.Run("the votes are counted with queries that don't grow with the labels", func(t *testing.T) {
			pr, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 1)
			require.NoError(t, err)
			count := func() int64 {
				// a vote queues the pull request for the issue indexer, which reads it with about 20 queries in the
				// background: sometimes twice, so two readings in a row could both include them
				require.NoError(t, queue.GetManager().FlushAll(t.Context(), 10*time.Second))
				var n int64
				for range 5 { // a stray query of another goroutine can land in one reading
					a := countQueries(t, func() {
						_, err := pull_service.CountedReviewLabelVotes(db.DefaultContext, pr)
						require.NoError(t, err)
					})
					if a == n {
						return a
					}
					n = a
				}
				return n
			}
			oneLabel := count()
			// user8 now also votes on Verified (as a team member with write access) and on Team: same voters, more votes
			vote(member, 1, "Verified")
			assert.Equal(t, oneLabel, count())
			vote(member, 0, "Verified")
		})

		t.Run("pushers' votes don't count when the rule ignores pusher approvals, votes reset with the mode always", func(t *testing.T) {
			pushDir := t.TempDir()
			w := v
			w.User = url.UserPassword("user4", userPassword)
			doGitClone(pushDir, &w)(t)
			doGitAddSomeCommits(pushDir, "feature")(t)
			_, err := gitPush(t, pushDir, "origin", "feature")
			require.NoError(t, err)
			settled(1)
			assert.Empty(t, labelVetoes(1), "votes for the old head still count")

			yes, always := true, "always"
			editRule(&api.EditBranchProtectionOption{IgnorePusherApprovals: &yes})
			assert.Equal(t, []string{needsVerified}, labelVetoes(1), "user4 pushed")

			no := false
			editRule(&api.EditBranchProtectionOption{IgnorePusherApprovals: &no, DismissStaleApprovals: &yes, DismissStaleApprovalsMode: &always})
			assert.Equal(t, []string{needsVerified, needsTeam}, labelVetoes(1), "no vote was given for the new head")
			vote(writer, 1, "Verified")
			vote(member, 1, "Team")
			assert.Empty(t, labelVetoes(1))
			editRule(&api.EditBranchProtectionOption{DismissStaleApprovals: &no})
		})

		t.Run("an organization rule takes organization labels only", func(t *testing.T) {
			call(token, "POST", repoAPI+"/branches", &api.CreateBranchRepoOption{BranchName: "gate", OldBranchName: base}, http.StatusCreated)
			call(token, "POST", repoAPI+"/pulls", &api.CreatePullRequestOption{Head: "feature", Base: "gate", Title: "gate"}, http.StatusCreated)
			settled(2)
			call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "Gate", MaxValue: 1}, http.StatusCreated)
			call(token, "POST", "/api/v1/orgs/org3/branch_protections", &api.CreateOrgBranchProtectionOption{
				CreateBranchProtectionOption: api.CreateBranchProtectionOption{RuleName: "gate", ReviewLabelRequirements: []*api.ReviewLabelRequirement{{Label: "Gate", MinValue: 1}}},
				ApplyToSelectedRepos:         true, Repos: []string{"rlh"},
			}, http.StatusCreated)
			outer.Cleanup(func() {
				MakeRequest(outer, NewRequest(outer, "DELETE", "/api/v1/orgs/org3/branch_protections/gate").AddTokenAuth(token), http.StatusNoContent)
			})
			call(writer, "POST", repoAPI+"/pulls/2/reviews", &api.CreatePullReviewOptions{Event: api.ReviewStateComment, Labels: []*api.ReviewLabelVote{{Label: "Gate", Value: 1}}}, http.StatusOK)
			assert.Equal(t, []string{`The required review label "Gate" does not exist`}, labelVetoes(2), "the repository's own Gate label doesn't meet it")
		})

		t.Run("without a pull ref the page renders and every requirement is unmet", func(t *testing.T) {
			_, _, runErr := git.NewCommand(git.DefaultContext, "update-ref", "-d", "refs/pull/2/head").RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
			require.NoError(t, runErr)
			owner.MakeRequest(t, NewRequest(t, "GET", "/org3/rlh/pulls/2"), http.StatusOK) // shown as broken
			assert.Equal(t, []string{`The review label "Gate" can't be checked: the pull request has no head commit`}, labelVetoes(2))

			pr, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 2)
			require.NoError(t, err)
			rules, err := git_model.GetPullRequestRules(db.DefaultContext, repo.ID, "gate")
			require.NoError(t, err)
			require.Len(t, rules, 1)
			pb := rules[0]
			statuses, err := pull_service.EvaluateReviewLabelRequirements(db.DefaultContext, pb, pr)
			require.NoError(t, err)
			require.Len(t, statuses, 1)
			assert.False(t, statuses[0].Satisfied)
			assert.True(t, statuses[0].NoHead)
		})

		t.Run("voters are shown to those who manage the labels", func(t *testing.T) {
			var labels []*api.ReviewLabel
			DecodeJSON(t, call(reader, "GET", repoAPI+"/review_labels", nil, http.StatusOK), &labels)
			for _, l := range labels {
				assert.Empty(t, l.Voters, l.Name)
			}
			DecodeJSON(t, call(token, "GET", repoAPI+"/review_labels", nil, http.StatusOK), &labels)
			require.Len(t, labels, 4)
			assert.NotEmpty(t, labels[1].Voters, labels[1].Name)
		})

		t.Run("a transfer refuses to leave a value without voters and drops the old owner's teams", func(t *testing.T) {
			var other api.Repository
			DecodeJSON(t, call(token, "POST", "/api/v1/orgs/org3/repos", &api.CreateRepoOption{Name: "rlt"}, http.StatusCreated), &other)
			var only api.ReviewLabel
			DecodeJSON(t, call(token, "POST", "/api/v1/repos/org3/rlt/review_labels", &api.ReviewLabelOption{
				Name: "Team", MaxValue: 1, Voters: []*api.ReviewLabelVoters{{Value: 1, Teams: []string{"rlh-voters"}}},
			}, http.StatusCreated), &only)
			call(token, "POST", "/api/v1/repos/org3/rlt/transfer", &api.TransferRepoOption{NewOwner: "user2"}, http.StatusUnprocessableEntity)

			call(token, "PUT", fmt.Sprintf("/api/v1/repos/org3/rlt/review_labels/%d", only.ID), &api.ReviewLabelOption{
				Name: "Team", MaxValue: 1, Voters: []*api.ReviewLabelVoters{{Value: 1, Teams: []string{"rlh-voters"}, Usernames: []string{"user5"}}},
			}, http.StatusOK)
			call(token, "POST", "/api/v1/repos/org3/rlt/transfer", &api.TransferRepoOption{NewOwner: "user2"}, http.StatusAccepted)
			l, err := issues_model.GetOwnReviewLabel(db.DefaultContext, 0, other.ID, only.ID)
			require.NoError(t, err)
			require.Len(t, l.Voters, 1)
			assert.Equal(t, []int64{5}, l.Voters[0].UserIDs)
			assert.Empty(t, l.Voters[0].TeamIDs, "the old owner's team is dropped")
		})

		t.Run("a comment review that only votes wakes auto merge", func(t *testing.T) {
			editRule(&api.EditBranchProtectionOption{ReviewLabelRequirements: []*api.ReviewLabelRequirement{{Label: "Verified", MinValue: 1}}})
			vote(member, -1, "Verified")
			call(token, "POST", repoAPI+"/pulls/1/merge", map[string]any{"Do": "merge", "merge_when_checks_succeed": true}, http.StatusCreated)
			pr, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 1)
			require.NoError(t, err)
			require.False(t, pr.HasMerged)
			vote(member, 0, "Verified")
			pr, err = issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 1)
			require.NoError(t, err)
			assert.True(t, pr.HasMerged)
		})
	})
}
