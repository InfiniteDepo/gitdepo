// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/services/forms"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The merge check lists every check that blocks a merge (a branch rule's checks under the default branch protection
// too), the merge refuses with the first one, and refs/pull-requests/<n>/from follows the pull request head and
// outlives its branch.
func TestPullMergeCheck(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.Repository.DefaultBranchProtection, true)()
		bumpSettingsRevision(t)

		session := loginUser(t, "user2")
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteUser)
		reviewer := loginUser(t, "user4")
		reviewerToken := getTokenForLoggedInUser(t, reviewer, auth_model.AccessTokenScopeWriteRepository)
		api2 := func(method, path string, body any, status int) *http.Response {
			t.Helper()
			req := NewRequestWithJSON(t, method, "/api/v1/repos/user2/pmc"+path, body).AddTokenAuth(token)
			return MakeRequest(t, req, status).Result()
		}

		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/user/repos", &api.CreateRepoOption{Name: "pmc", AutoInit: true, Readme: "Default"}).AddTokenAuth(token), http.StatusCreated)
		repo, pb := defaultProtection(t, "user2", "pmc")
		require.NotNil(t, pb, "the default branch is protected")
		write := "write"
		api2("PUT", "/collaborators/user4", &api.AddCollaboratorOption{Permission: &write}, http.StatusNoContent)

		dir := t.TempDir()
		v := *u
		v.Path = "user2/pmc.git"
		v.User = url.UserPassword("user2", userPassword)
		doGitClone(dir, &v)(t)
		doGitCreateBranch(dir, "feature")(t)
		doGitAddSomeCommits(dir, "feature")(t)
		_, err := gitPush(t, dir, "origin", "feature")
		require.NoError(t, err)
		api2("POST", "/pulls", &api.CreatePullRequestOption{Head: "feature", Base: repo.DefaultBranch, Title: "feature"}, http.StatusCreated)

		waitChecked := func() {
			t.Helper()
			require.Eventually(t, func() bool {
				pr, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 1)
				return err == nil && pr.Status != issues_model.PullRequestStatusChecking && !pullTaskRunning()
			}, 15*time.Second, 50*time.Millisecond)
		}
		mergeCheck := func(token string) api.PullMergeCheck {
			t.Helper()
			resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/pmc/pulls/1/merge-check").AddTokenAuth(token), http.StatusOK)
			var check api.PullMergeCheck
			DecodeJSON(t, resp, &check)
			return check
		}
		checks := func(c api.PullMergeCheck) []string {
			var keys []string
			for _, v := range c.Vetoes {
				keys = append(keys, v.Check)
			}
			return keys
		}
		repoGit := func(args ...string) (string, error) {
			out, _, err := git.NewCommand(git.DefaultContext).AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{Dir: repo_model.RepoPath("user2", "pmc")})
			return strings.TrimSpace(out), err
		}
		headOf := func(branch string) string {
			t.Helper()
			out, _, err := git.NewCommand(git.DefaultContext, "rev-parse").AddDynamicArguments(branch).RunStdString(&git.RunOpts{Dir: dir})
			require.NoError(t, err)
			return strings.TrimSpace(out)
		}

		t.Run("the default branch protection lets a writer merge", func(t *testing.T) {
			waitChecked()
			check := mergeCheck(token)
			assert.True(t, check.CanMerge, "%v", check.Vetoes)
			assert.Empty(t, check.Vetoes)
		})

		t.Run("refs/pull-requests/<n>/from is the pull request head", func(t *testing.T) {
			from, err := repoGit("rev-parse", "refs/pull-requests/1/from")
			require.NoError(t, err)
			assert.Equal(t, headOf("feature"), from)
			target, err := repoGit("symbolic-ref", "refs/pull-requests/1/from")
			require.NoError(t, err)
			assert.Equal(t, "refs/pull/1/head", target, "an alias, the head is stored once")

			// clients see and fetch it
			out, _, err := git.NewCommand(git.DefaultContext, "ls-remote", "origin", "refs/pull-requests/*").RunStdString(&git.RunOpts{Dir: dir})
			require.NoError(t, err)
			assert.Contains(t, out, headOf("feature")+"\trefs/pull-requests/1/from")
		})

		t.Run("vetoes list every check of the default branch protection", func(t *testing.T) {
			one, yes := int64(1), true
			api2("PATCH", "/branch_protections/"+repo.DefaultBranch, &api.EditBranchProtectionOption{RequiredApprovals: &one, BlockOnRejectedReviews: &yes}, http.StatusOK)
			req := NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/pmc/pulls/1/reviews", &api.CreatePullReviewOptions{Event: api.ReviewStateRequestChanges, Body: "needs work"}).AddTokenAuth(reviewerToken)
			MakeRequest(t, req, http.StatusOK)

			check := mergeCheck(token)
			assert.False(t, check.CanMerge)
			assert.Equal(t, []string{"approvals", "requested_changes"}, checks(check))

			// the merge refuses with the first of them
			req = NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/pmc/pulls/1/merge", &forms.MergePullRequestForm{Do: "merge"}).AddTokenAuth(token)
			assert.Contains(t, MakeRequest(t, req, http.StatusMethodNotAllowed).Body.String(), "Does not have enough approvals")

			// a reader who may not merge is told so first
			check = mergeCheck(getTokenForLoggedInUser(t, loginUser(t, "user5"), auth_model.AccessTokenScopeReadRepository))
			assert.Equal(t, []string{"permission", "approvals", "requested_changes"}, checks(check))

			// the merge box shows the list
			resp := session.MakeRequest(t, NewRequest(t, "GET", "/user2/pmc/pulls/1"), http.StatusOK)
			doc := NewHTMLParser(t, resp.Body)
			var items []string
			doc.Find(".merge-vetoes li").Each(func(_ int, s *goquery.Selection) { items = append(items, s.Text()) })
			assert.Equal(t, []string{"Not enough approvals.", "A reviewer requested changes (needs work)."}, items)
			assert.Contains(t, doc.Find(".merge-vetoes summary").Text(), "2 checks block this merge")
		})

		t.Run("the merge box shows each check once", func(t *testing.T) {
			rules := []*api.ApprovalRule{{Name: "first", RequiredCount: 1, Usernames: []string{"user4"}}, {Name: "second", RequiredCount: 1, Usernames: []string{"user4"}}}
			api2("PATCH", "/branch_protections/"+repo.DefaultBranch, &api.EditBranchProtectionOption{ApprovalRules: rules}, http.StatusOK)
			defer api2("PATCH", "/branch_protections/"+repo.DefaultBranch, &api.EditBranchProtectionOption{ApprovalRules: []*api.ApprovalRule{}}, http.StatusOK)

			ruleVetoes := 0
			for _, c := range checks(mergeCheck(token)) {
				if c == "approval_rules" {
					ruleVetoes++
				}
			}
			assert.Equal(t, 2, ruleVetoes, "the API lists each rule")

			resp := session.MakeRequest(t, NewRequest(t, "GET", "/user2/pmc/pulls/1"), http.StatusOK)
			doc := NewHTMLParser(t, resp.Body)
			var items []string
			doc.Find(".merge-vetoes li").Each(func(_ int, s *goquery.Selection) { items = append(items, s.Text()) })
			assert.Equal(t, []string{"Not enough approvals.", "An approval rule is not satisfied.", "A reviewer requested changes (needs work)."}, items)
		})

		t.Run("refs/pull-requests/<n>/from follows a push and outlives the branch", func(t *testing.T) {
			doGitAddSomeCommits(dir, "feature")(t)
			_, err := gitPush(t, dir, "origin", "feature")
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				from, err := repoGit("rev-parse", "refs/pull-requests/1/from")
				return err == nil && from == headOf("feature")
			}, 15*time.Second, 50*time.Millisecond)
			waitChecked()

			api2("DELETE", "/branches/feature", nil, http.StatusNoContent)
			from, err := repoGit("rev-parse", "refs/pull-requests/1/from")
			require.NoError(t, err)
			assert.Equal(t, headOf("feature"), from)
		})

		t.Run("pushes to refs/pull-requests are refused", func(t *testing.T) {
			before, err := repoGit("rev-parse", "refs/pull/1/head")
			require.NoError(t, err)
			doGitCreateBranch(dir, "other")(t)
			doGitAddSomeCommits(dir, "other")(t)
			for _, ref := range []string{"HEAD:refs/pull-requests/1/from", "+HEAD~2:refs/pull-requests/1/from"} {
				stderr, err := gitPush(t, dir, "origin", ref)
				require.Error(t, err, ref)
				assert.Contains(t, stderr, "deny updating a hidden ref", ref)
			}
			_, err = gitPush(t, dir, "origin", "HEAD:refs/pull-requests/2/from")
			require.Error(t, err)
			after, err := repoGit("rev-parse", "refs/pull/1/head")
			require.NoError(t, err)
			assert.Equal(t, before, after, "the pull request head is unchanged")
			_, err = repoGit("rev-parse", "--verify", "refs/pull-requests/2/from")
			require.Error(t, err)

			stderr, err := gitPush(t, dir, "origin", ":refs/pull-requests/1/from")
			require.Error(t, err)
			assert.Contains(t, stderr, "deny deleting a hidden ref")
			target, err := repoGit("symbolic-ref", "refs/pull-requests/1/from")
			require.NoError(t, err)
			assert.Equal(t, "refs/pull/1/head", target)
			after, err = repoGit("rev-parse", "refs/pull/1/head")
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})

		t.Run("a missing head branch under a status check rule is a veto", func(t *testing.T) {
			// an open pull request whose branch is gone without the server closing it (deleted on disk)
			doGitCreateBranch(dir, "gone")(t)
			doGitAddSomeCommits(dir, "gone")(t)
			_, err := gitPush(t, dir, "origin", "gone")
			require.NoError(t, err)
			api2("POST", "/pulls", &api.CreatePullRequestOption{Head: "gone", Base: repo.DefaultBranch, Title: "gone"}, http.StatusCreated)
			require.Eventually(t, func() bool {
				pr, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 2)
				return err == nil && pr.Status != issues_model.PullRequestStatusChecking && !pullTaskRunning()
			}, 15*time.Second, 50*time.Millisecond)
			_, err = repoGit("update-ref", "-d", "refs/heads/gone")
			require.NoError(t, err)

			yes := true
			api2("PATCH", "/branch_protections/"+repo.DefaultBranch, &api.EditBranchProtectionOption{EnableStatusCheck: &yes, StatusCheckContexts: []string{"ci"}}, http.StatusOK)
			resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/pmc/pulls/2/merge-check").AddTokenAuth(token), http.StatusOK)
			var check api.PullMergeCheck
			DecodeJSON(t, resp, &check)
			assert.False(t, check.CanMerge)
			assert.Contains(t, checks(check), "head_branch_missing")

			// neither a merge nor a merge when checks succeed
			req := NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/pmc/pulls/2/merge", &forms.MergePullRequestForm{Do: "merge"}).AddTokenAuth(token)
			MakeRequest(t, req, http.StatusMethodNotAllowed)
			req = NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/pmc/pulls/2/merge", &forms.MergePullRequestForm{Do: "merge", MergeWhenChecksSucceed: true}).AddTokenAuth(token)
			MakeRequest(t, req, http.StatusMethodNotAllowed)
			pr2, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 2)
			require.NoError(t, err)
			exists, _, err := pull_model.GetScheduledMergeByPullID(db.DefaultContext, pr2.ID)
			require.NoError(t, err)
			assert.False(t, exists, "no auto merge scheduled")

			resp = session.MakeRequest(t, NewRequest(t, "GET", "/user2/pmc/pulls/2"), http.StatusOK)
			assert.Contains(t, NewHTMLParser(t, resp.Body).Find(".merge-vetoes").Text(), "The head branch does not exist.")
		})

		t.Run("a check that fails with an error leaves the list out", func(t *testing.T) {
			// the status check rule above reads the pull request head, which is gone from disk after the vetoes before it
			doGitCreateBranch(dir, "broken")(t)
			doGitAddSomeCommits(dir, "broken")(t)
			_, err := gitPush(t, dir, "origin", "broken")
			require.NoError(t, err)
			api2("POST", "/pulls", &api.CreatePullRequestOption{Head: "broken", Base: repo.DefaultBranch, Title: "broken"}, http.StatusCreated)
			require.Eventually(t, func() bool {
				pr, err := issues_model.GetPullRequestByIndex(db.DefaultContext, repo.ID, 3)
				return err == nil && pr.Status != issues_model.PullRequestStatusChecking && !pullTaskRunning()
			}, 15*time.Second, 50*time.Millisecond)
			_, err = repoGit("update-ref", "-d", "refs/pull/3/head")
			require.NoError(t, err)

			// user5 may not merge: that veto comes first, the error after it
			resp := loginUser(t, "user5").MakeRequest(t, NewRequest(t, "GET", "/user2/pmc/pulls/3"), http.StatusOK)
			assert.Zero(t, NewHTMLParser(t, resp.Body).Find(".merge-vetoes").Length(), "no partial list")
		})
	})
}
