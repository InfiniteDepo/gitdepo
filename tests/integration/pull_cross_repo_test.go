// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"path"
	"testing"

	auth_model "forgejo.org/models/auth"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/translation"
	pull_service "forgejo.org/services/pull"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPullCrossRepo covers pull requests between repositories of one organization that are not forks (#55).
func TestPullCrossRepo(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{Name: "user2"})
		org := unittest.AssertExistsAndLoadBean(t, &user_model.User{Name: "org3"})
		session := loginUser(t, owner.Name)
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
		locale := translation.NewLocale("en-US")

		base := forgery.CreateRepository(t, org, &forgery.CreateRepositoryOptions{Name: "cross-base", Files: forgery.FilesInit{}})
		head := forgery.CreateRepository(t, org, &forgery.CreateRepositoryOptions{Name: "cross-head"})
		hidden := forgery.CreateRepository(t, org, &forgery.CreateRepositoryOptions{Name: "cross-hidden", IsPrivate: true})
		unrelated := forgery.CreateRepository(t, org, &forgery.CreateRepositoryOptions{Name: "cross-unrelated", Files: forgery.FilesInit{Readme: "Default"}})

		// head and hidden are copies of base (pushed, not forked); unrelated has its own history
		remote := func(repo *repo_model.Repository) *url.URL {
			r := *u
			r.Path = repo.FullName() + ".git"
			r.User = url.UserPassword(owner.Name, userPassword)
			return &r
		}
		dst := t.TempDir()
		doGitClone(dst, remote(base))(t)
		doGitAddRemote(dst, "head", remote(head))(t)
		doGitAddRemote(dst, "hidden", remote(hidden))(t)
		doGitPushTestRepository(dst, "head", "main")(t)
		doGitPushTestRepository(dst, "hidden", "main")(t)
		for _, branch := range []string{"feature", "feature2"} {
			doGitCheckoutBranch(dst, "main")(t)
			doGitCreateBranch(dst, branch)(t)
			doGitAddSomeCommits(dst, branch)(t)
			doGitPushTestRepository(dst, "head", branch)(t)
		}
		doGitPushTestRepository(dst, "hidden", "feature")(t)
		other := t.TempDir()
		doGitClone(other, remote(unrelated))(t)
		doGitCreateBranch(other, "other")(t)
		doGitAddSomeCommits(other, "other")(t)
		doGitPushTestRepository(other, "origin", "other")(t)

		comparePath := func(repo *repo_model.Repository, branch string) string {
			return fmt.Sprintf("/%s/compare/main...%s:%s", base.FullName(), repo.FullName(), branch)
		}
		webCreate := func(t *testing.T, session *TestSession, repo *repo_model.Repository, branch string, status int) string {
			t.Helper()
			req := NewRequestWithValues(t, "POST", comparePath(repo, branch), map[string]string{"title": "from " + repo.Name})
			resp := session.MakeRequest(t, req, status)
			if status == http.StatusOK {
				return test.RedirectURL(resp)
			}
			var body struct{ ErrorMessage string }
			DecodeJSON(t, resp, &body)
			return body.ErrorMessage
		}
		apiCreate := func(t *testing.T, token string, repo *repo_model.Repository, branch string, status int) *api.PullRequest {
			t.Helper()
			req := NewRequestWithJSON(t, "POST", "/api/v1/repos/"+base.FullName()+"/pulls", &api.CreatePullRequestOption{
				Head:  repo.FullName() + ":" + branch,
				Base:  "main",
				Title: "api from " + repo.Name,
			}).AddTokenAuth(token)
			resp := MakeRequest(t, req, status)
			if status != http.StatusCreated {
				return nil
			}
			pr := &api.PullRequest{}
			DecodeJSON(t, resp, pr)
			return pr
		}

		t.Run("refused while the organization doesn't allow it", func(t *testing.T) {
			resp := session.MakeRequest(t, NewRequest(t, "GET", comparePath(head, "feature")), http.StatusOK)
			assert.Zero(t, NewHTMLParser(t, resp.Body).Find("#new-issue").Length(), "no pull request form")
			assert.Equal(t, string(locale.Tr("repo.pulls.cross_repo_not_allowed")), webCreate(t, session, head, "feature", http.StatusBadRequest))
			apiCreate(t, token, head, "feature", http.StatusUnprocessableEntity)
		})

		t.Run("refused while the site doesn't allow it", func(t *testing.T) {
			require.NoError(t, pull_service.SetOrgAllowCrossRepoPulls(t.Context(), org, true))
			defer func() { require.NoError(t, pull_service.SetOrgAllowCrossRepoPulls(t.Context(), org, false)) }()
			defer test.MockVariableValue(&setting.Repository.PullRequest.AllowCrossRepoInOrg, false)()
			assert.Equal(t, string(locale.Tr("repo.pulls.cross_repo_not_allowed")), webCreate(t, session, head, "feature", http.StatusBadRequest))
			apiCreate(t, token, head, "feature", http.StatusUnprocessableEntity)
		})

		// an organization owner turns it on, recorded in the audit log
		since := auditMaxID(t)
		session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/branches/cross_repo_pulls", map[string]string{"allow": "on"}), http.StatusSeeOther)
		allowed, err := pull_service.OrgAllowsCrossRepoPulls(t.Context(), org.ID)
		require.NoError(t, err)
		require.True(t, allowed)
		assert.Equal(t, map[string]any{"mode": "on"}, auditData(t, auditOne(t, since, "org.cross_repo_pulls.changed"))["after"])
		resp := session.MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/branches"), http.StatusOK)
		_, checked := NewHTMLParser(t, resp.Body).Find("#cross-repo-pulls").Attr("checked")
		assert.True(t, checked)

		t.Run("picker lists the organization's repositories", func(t *testing.T) {
			resp := session.MakeRequest(t, NewRequest(t, "GET", "/"+base.FullName()+"/compare/main...main"), http.StatusOK)
			body := resp.Body.String()
			assert.Contains(t, body, head.FullName()+":main")
			assert.Contains(t, body, hidden.FullName()+":main")
		})

		var merged string
		t.Run("open, review and merge", func(t *testing.T) {
			link := webCreate(t, session, head, "feature", http.StatusOK)
			require.Regexp(t, "^/"+base.FullName()+"/pulls/[0-9]+$", link)
			merged = path.Base(link)

			pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: base.ID, HeadRepoID: head.ID, HeadBranch: "feature"})
			assert.Equal(t, 1, pr.CommitsAhead)

			reviewer := loginUser(t, "user1")
			reviewToken := getTokenForLoggedInUser(t, reviewer, auth_model.AccessTokenScopeWriteRepository)
			req := NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/%s/pulls/%s/reviews", base.FullName(), merged), &api.CreatePullReviewOptions{
				Body: "looks good", Event: api.ReviewStateApproved,
			}).AddTokenAuth(reviewToken)
			MakeRequest(t, req, http.StatusOK)

			testPullMerge(t, session, org.Name, base.Name, merged, repo_model.MergeStyleMerge, false)
			session.MakeRequest(t, NewRequest(t, "GET", "/"+base.FullName()+"/raw/branch/main/file-feature.txt"), http.StatusOK)
		})

		t.Run("no read access to the head repository", func(t *testing.T) {
			reader := forgery.CreateUser(t, nil)
			require.NoError(t, repo_module.AddCollaborator(t.Context(), base, reader, perm.AccessModeRead))
			readerSession := loginUser(t, reader.Name)
			readerToken := getTokenForLoggedInUser(t, readerSession, auth_model.AccessTokenScopeWriteRepository)
			readerSession.MakeRequest(t, NewRequest(t, "GET", comparePath(hidden, "feature")), http.StatusNotFound)
			readerSession.MakeRequest(t, NewRequestWithValues(t, "POST", comparePath(hidden, "feature"), map[string]string{"title": "x"}), http.StatusNotFound)
			apiCreate(t, readerToken, hidden, "feature", http.StatusNotFound)
		})

		t.Run("no shared history", func(t *testing.T) {
			assert.Equal(t, string(locale.Tr("repo.pulls.no_shared_history")), webCreate(t, session, unrelated, "other", http.StatusBadRequest))
			apiCreate(t, token, unrelated, "other", http.StatusUnprocessableEntity)
			unittest.AssertNotExistsBean(t, &issues_model.PullRequest{BaseRepoID: base.ID, HeadRepoID: unrelated.ID})
		})

		apiPR := apiCreate(t, token, head, "feature2", http.StatusCreated)
		require.NotNil(t, apiPR.Head)
		assert.Equal(t, head.ID, apiPR.Head.RepoID)

		t.Run("maintainer edits need write access to the head repository", func(t *testing.T) {
			pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: apiPR.ID})
			require.NoError(t, pr.LoadIssue(t.Context()))
			require.NoError(t, pull_service.SetAllowEdits(t.Context(), owner, pr, true))
			maintainer := forgery.CreateUser(t, nil)
			require.NoError(t, repo_module.AddCollaborator(t.Context(), base, maintainer, perm.AccessModeWrite))
			headPerm, err := access_model.GetUserRepoPermission(t.Context(), head, maintainer)
			require.NoError(t, err)
			assert.False(t, issues_model.CanMaintainerWriteToBranch(t.Context(), headPerm, "feature2", maintainer, access_model.GetUserRepoPermission))

			basePerm, err := access_model.GetUserRepoPermission(t.Context(), base, maintainer)
			require.NoError(t, err)
			mergeAllowed, _, err := pull_service.IsUserAllowedToUpdate(t.Context(), pr, maintainer, headPerm, basePerm)
			require.NoError(t, err)
			assert.False(t, mergeAllowed)

			// with write access to the head repository of their own they may
			require.NoError(t, repo_module.AddCollaborator(t.Context(), head, maintainer, perm.AccessModeWrite))
			headPerm, err = access_model.GetUserRepoPermission(t.Context(), head, maintainer)
			require.NoError(t, err)
			assert.True(t, issues_model.CanMaintainerWriteToBranch(t.Context(), headPerm, "feature2", maintainer, access_model.GetUserRepoPermission))
		})

		t.Run("head repository deleted", func(t *testing.T) {
			require.NoError(t, repo_service.DeleteRepository(t.Context(), owner, head, false))
			link := fmt.Sprintf("/%s/pulls/%d", base.FullName(), apiPR.Index)
			session.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK)
			session.MakeRequest(t, NewRequest(t, "GET", link+"/files"), http.StatusOK)
			session.MakeRequest(t, NewRequest(t, "GET", "/"+base.FullName()+"/pulls/"+merged), http.StatusOK)
		})
	})
}
