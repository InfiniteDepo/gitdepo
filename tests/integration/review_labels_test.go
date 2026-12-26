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
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	api "forgejo.org/modules/structs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Review labels: who may vote what, a veto blocks the merge, votes of a label that resets on push stop counting after
// a push, a requirement with paths applies only when matching files change, and every label change is audited.
func TestReviewLabels(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		owner := loginUser(t, "user2")
		token := getTokenForLoggedInUser(t, owner, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteUser)
		tokenOf := func(name string) string {
			return getTokenForLoggedInUser(t, loginUser(t, name), auth_model.AccessTokenScopeWriteRepository)
		}
		writer, reader, writer2 := tokenOf("user4"), tokenOf("user5"), tokenOf("user8")
		call := func(token, method, path string, body any, status int) *httptest.ResponseRecorder {
			t.Helper()
			return MakeRequest(t, NewRequestWithJSON(t, method, path, body).AddTokenAuth(token), status)
		}
		repoAPI := "/api/v1/repos/user2/rl"

		var created api.Repository
		DecodeJSON(t, call(token, "POST", "/api/v1/user/repos", &api.CreateRepoOption{Name: "rl", AutoInit: true, Readme: "Default"}, http.StatusCreated), &created)
		base := created.DefaultBranch
		write, read := "write", "read"
		call(token, "PUT", repoAPI+"/collaborators/user4", &api.AddCollaboratorOption{Permission: &write}, http.StatusNoContent)
		call(token, "PUT", repoAPI+"/collaborators/user8", &api.AddCollaboratorOption{Permission: &write}, http.StatusNoContent)
		call(token, "PUT", repoAPI+"/collaborators/user5", &api.AddCollaboratorOption{Permission: &read}, http.StatusNoContent)

		dir := t.TempDir()
		v := *u
		v.Path = "user2/rl.git"
		v.User = url.UserPassword("user2", userPassword)
		doGitClone(dir, &v)(t)
		doGitCreateBranch(dir, "feature")(t)
		doGitAddSomeCommits(dir, "feature")(t)
		_, err := gitPush(t, dir, "origin", "feature")
		require.NoError(t, err)
		call(token, "POST", repoAPI+"/pulls", &api.CreatePullRequestOption{Head: "feature", Base: base, Title: "feature"}, http.StatusCreated)

		var verified, qa api.ReviewLabel
		t.Run("labels are created and audited", func(t *testing.T) {
			since := auditMaxID(t)
			DecodeJSON(t, call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "Verified", MinValue: -1, MaxValue: 1, Veto: true}, http.StatusCreated), &verified)
			e := auditOne(t, since, "repo.review_label.created")
			assert.Equal(t, "Verified", e.TargetName)
			assert.Equal(t, true, auditData(t, e)["veto"])

			since = auditMaxID(t)
			DecodeJSON(t, call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{
				Name: "QA", MaxValue: 1, ResetOnPush: true, Voters: []*api.ReviewLabelVoters{{Value: 1, Usernames: []string{"user5"}}},
			}, http.StatusCreated), &qa)
			auditOne(t, since, "repo.review_label.created")
			assert.Equal(t, []string{"user5"}, qa.Voters[0].Usernames)

			call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "verified", MinValue: -1, MaxValue: 1}, http.StatusConflict)
			call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "Bad", MaxValue: 1, Veto: true}, http.StatusUnprocessableEntity)
			call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "Bad", MaxValue: 1, Voters: []*api.ReviewLabelVoters{{Value: 2, Usernames: []string{"user5"}}}}, http.StatusUnprocessableEntity)
			call(token, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "Bad", MaxValue: 1, Voters: []*api.ReviewLabelVoters{{Value: 1, Usernames: []string{"org3"}}}}, http.StatusUnprocessableEntity)
			call(writer, "POST", repoAPI+"/review_labels", &api.ReviewLabelOption{Name: "Mine", MaxValue: 1}, http.StatusForbidden)

			var labels []*api.ReviewLabel
			DecodeJSON(t, call(reader, "GET", repoAPI+"/review_labels", nil, http.StatusOK), &labels)
			assert.Len(t, labels, 2, "reviewers see the labels")
		})

		protection := func(reqs []*api.ReviewLabelRequirement) {
			t.Helper()
			resp := call(token, "PATCH", repoAPI+"/branch_protections/"+base, &api.EditBranchProtectionOption{ReviewLabelRequirements: reqs}, http.StatusOK)
			var bp api.BranchProtection
			DecodeJSON(t, resp, &bp)
			assert.Len(t, bp.ReviewLabelRequirements, len(reqs))
		}
		since := auditMaxID(t)
		call(token, "POST", repoAPI+"/branch_protections", &api.CreateBranchProtectionOption{RuleName: base, ReviewLabelRequirements: []*api.ReviewLabelRequirement{
			{Label: "Verified", MinValue: 1}, {Label: "QA", MinValue: 1, PathPatterns: "docs/**"},
		}}, http.StatusCreated)
		assert.Contains(t, auditData(t, auditOne(t, since, "repo.branch_protection.created"))["review_label_requirements"], "Verified>=1")
		call(token, "PATCH", repoAPI+"/branch_protections/"+base, &api.EditBranchProtectionOption{ReviewLabelRequirements: []*api.ReviewLabelRequirement{{Label: "x", MinValue: 11}}}, http.StatusUnprocessableEntity)

		repo, err := repo_model.GetRepositoryByOwnerAndName(db.DefaultContext, "user2", "rl")
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			pr, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 1)
			return err == nil && pr.Status != issues_model.PullRequestStatusChecking && !pullTaskRunning()
		}, 15*time.Second, 50*time.Millisecond)

		labelVetoes := func() []string {
			t.Helper()
			var check api.PullMergeCheck
			DecodeJSON(t, call(token, "GET", repoAPI+"/pulls/1/merge-check", nil, http.StatusOK), &check)
			var msgs []string
			for _, v := range check.Vetoes {
				if v.Check == "review_labels" {
					msgs = append(msgs, v.Message)
				}
			}
			return msgs
		}
		vote := func(token string, status int, votes ...*api.ReviewLabelVote) *httptest.ResponseRecorder {
			t.Helper()
			return call(token, "POST", repoAPI+"/pulls/1/reviews", &api.CreatePullReviewOptions{Event: api.ReviewStateComment, Labels: votes}, status)
		}

		t.Run("a requirement blocks until it is met, a path condition only when its files change", func(t *testing.T) {
			assert.Equal(t, []string{`The review label "Verified" needs a vote of +1`}, labelVetoes())
		})

		t.Run("who may vote what", func(t *testing.T) {
			vote(token, http.StatusForbidden, &api.ReviewLabelVote{Label: "Verified", Value: 1})  // the poster
			vote(reader, http.StatusForbidden, &api.ReviewLabelVote{Label: "Verified", Value: 1}) // no write access
			vote(writer, http.StatusForbidden, &api.ReviewLabelVote{Label: "QA", Value: 1})       // not listed
			vote(writer, http.StatusUnprocessableEntity, &api.ReviewLabelVote{Label: "Verified", Value: 2})
			vote(writer, http.StatusUnprocessableEntity, &api.ReviewLabelVote{Label: "Nope", Value: 1})
			call(writer, "POST", repoAPI+"/pulls/1/reviews", &api.CreatePullReviewOptions{Event: api.ReviewStatePending, Labels: []*api.ReviewLabelVote{{Label: "Verified", Value: 1}}}, http.StatusUnprocessableEntity)
			vote(reader, http.StatusOK, &api.ReviewLabelVote{Label: "QA", Value: 1}) // listed, read access is enough
			assert.NotEmpty(t, labelVetoes(), "nothing counted on Verified")

			var review api.PullReview
			DecodeJSON(t, vote(writer, http.StatusOK, &api.ReviewLabelVote{Label: "verified", Value: 1}), &review)
			assert.Equal(t, []*api.ReviewLabelVote{{Label: "Verified", Value: 1}}, review.Labels)
			assert.Empty(t, labelVetoes())
		})

		t.Run("a veto blocks the merge", func(t *testing.T) {
			vote(writer2, http.StatusOK, &api.ReviewLabelVote{Label: "Verified", Value: -1})
			assert.Equal(t, []string{`The review label "Verified" has a veto`}, labelVetoes())
			resp := call(token, "POST", repoAPI+"/pulls/1/merge", map[string]string{"Do": "merge"}, http.StatusMethodNotAllowed)
			assert.Contains(t, resp.Body.String(), "has a veto")

			vote(writer2, http.StatusOK, &api.ReviewLabelVote{Label: "Verified", Value: 0}) // taken back
			assert.Empty(t, labelVetoes())
		})

		t.Run("the pull request page shows the votes, the review form takes them", func(t *testing.T) {
			resp := owner.MakeRequest(t, NewRequest(t, "GET", "/user2/rl/pulls/1"), http.StatusOK)
			votes := NewHTMLParser(t, resp.Body).Find(".review-label-votes").Text()
			assert.Contains(t, votes, "Verified")
			assert.Contains(t, votes, "+1 user4")
			assert.Contains(t, votes, "+1 user5")

			session := loginUser(t, "user8")
			resp = session.MakeRequest(t, NewRequest(t, "GET", "/user2/rl/pulls/1/files"), http.StatusOK)
			doc := NewHTMLParser(t, resp.Body)
			assert.Equal(t, 2, doc.Find(`#review-box select[name="label_votes"]`).Length())
			commitID, _ := doc.Find(`#review-box input[name="commit_id"]`).Attr("value")
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/user2/rl/pulls/1/files/reviews/submit", map[string]string{
				"type": "comment", "commit_id": commitID, "label_votes": fmt.Sprintf("%d:-1", verified.ID),
			}), http.StatusOK)
			assert.Equal(t, []string{`The review label "Verified" has a veto`}, labelVetoes())
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/user2/rl/pulls/1/files/reviews/submit", map[string]string{
				"type": "comment", "commit_id": commitID, "label_votes": fmt.Sprintf("%d:0", verified.ID),
			}), http.StatusOK)
			assert.Empty(t, labelVetoes())

			// the page names the unmet requirement
			protection([]*api.ReviewLabelRequirement{{Label: "Verified", MinValue: 1}, {Label: "Missing"}})
			resp = owner.MakeRequest(t, NewRequest(t, "GET", "/user2/rl/pulls/1"), http.StatusOK)
			assert.Contains(t, NewHTMLParser(t, resp.Body).Find(".review-label-requirement").Text(), "The required review label Missing does not exist.")
		})

		t.Run("a path condition applies when its files change, a reset label's votes don't count after a push", func(t *testing.T) {
			protection([]*api.ReviewLabelRequirement{{Label: "Verified", MinValue: 1}, {Label: "QA", MinValue: 1, PathPatterns: "file-*.txt"}})
			assert.Empty(t, labelVetoes(), "user5's QA vote counts for the head it was given for")

			doGitAddSomeCommits(dir, "feature")(t)
			_, err := gitPush(t, dir, "origin", "feature")
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				vetoes := labelVetoes()
				return len(vetoes) == 1 && vetoes[0] == `The review label "QA" needs a vote of +1`
			}, 15*time.Second, 100*time.Millisecond, "Verified keeps its votes, QA resets")
			require.Eventually(t, func() bool { return !pullTaskRunning() }, 15*time.Second, 50*time.Millisecond)
		})

		t.Run("label changes are audited, a deleted label fails its requirements", func(t *testing.T) {
			since := auditMaxID(t)
			call(token, "PUT", fmt.Sprintf("%s/review_labels/%d", repoAPI, qa.ID), &api.ReviewLabelOption{Name: "QA", MaxValue: 1, Voters: qa.Voters}, http.StatusOK)
			data := auditData(t, auditOne(t, since, "repo.review_label.updated"))
			assert.Equal(t, map[string]any{"reset_on_push": false}, data["after"])
			assert.Equal(t, []string{`The review label "QA" needs a vote of +1`}, labelVetoes(), "a vote the push made stale stays stale")

			since = auditMaxID(t)
			call(token, "DELETE", fmt.Sprintf("%s/review_labels/%d", repoAPI, qa.ID), nil, http.StatusNoContent)
			auditOne(t, since, "repo.review_label.deleted")
			assert.Equal(t, []string{`The required review label "QA" does not exist`}, labelVetoes())
			call(token, "DELETE", fmt.Sprintf("%s/review_labels/%d", repoAPI, qa.ID), nil, http.StatusNotFound)
		})

		t.Run("organization labels apply to its repositories and hide their own label of the name", func(t *testing.T) {
			orgAPI := "/api/v1/orgs/org3/review_labels"
			call(token, "POST", "/api/v1/repos/org3/repo3/review_labels", &api.ReviewLabelOption{Name: "Security", MaxValue: 1}, http.StatusCreated)
			since := auditMaxID(t)
			var security api.ReviewLabel
			DecodeJSON(t, call(token, "POST", orgAPI, &api.ReviewLabelOption{
				Name: "security", MinValue: -2, MaxValue: 2, Veto: true, Voters: []*api.ReviewLabelVoters{{Value: 2, Teams: []string{"team1"}}},
			}, http.StatusCreated), &security)
			e := auditOne(t, since, "org.review_label.created")
			assert.EqualValues(t, 3, e.OwnerID)
			assert.Equal(t, []string{"team1"}, security.Voters[0].Teams)

			var labels []*api.ReviewLabel
			DecodeJSON(t, call(token, "GET", "/api/v1/repos/org3/repo3/review_labels", nil, http.StatusOK), &labels)
			require.Len(t, labels, 1)
			assert.Equal(t, "security", labels[0].Name)
			assert.True(t, labels[0].Organization)

			call(writer, "POST", orgAPI, &api.ReviewLabelOption{Name: "x", MaxValue: 1}, http.StatusForbidden)
			call(token, "DELETE", fmt.Sprintf("/api/v1/repos/org3/repo3/review_labels/%d", security.ID), nil, http.StatusNotFound)

			since = auditMaxID(t)
			call(token, "PUT", fmt.Sprintf("%s/%d", orgAPI, security.ID), &api.ReviewLabelOption{Name: "security", MinValue: -2, MaxValue: 2}, http.StatusOK)
			auditOne(t, since, "org.review_label.updated")
			since = auditMaxID(t)
			call(token, "DELETE", fmt.Sprintf("%s/%d", orgAPI, security.ID), nil, http.StatusNoContent)
			auditOne(t, since, "org.review_label.deleted")
		})
	})
}
