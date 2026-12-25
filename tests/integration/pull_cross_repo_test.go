// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"testing"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/translation"
	"forgejo.org/services/branchworkflow"
	org_service "forgejo.org/services/org"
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
		webPost := func(t *testing.T, session *TestSession, link string, form map[string]string, status int) string {
			t.Helper()
			resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", link, form), status)
			if status == http.StatusOK {
				return test.RedirectURL(resp)
			}
			if status != http.StatusBadRequest {
				return ""
			}
			var body struct{ ErrorMessage string }
			DecodeJSON(t, resp, &body)
			return body.ErrorMessage
		}
		webCreate := func(t *testing.T, session *TestSession, repo *repo_model.Repository, branch string, status int) string {
			t.Helper()
			return webPost(t, session, comparePath(repo, branch), map[string]string{"title": "from " + repo.Name}, status)
		}
		apiCreateHead := func(t *testing.T, token, head string, status int) (*api.PullRequest, string) {
			t.Helper()
			req := NewRequestWithJSON(t, "POST", "/api/v1/repos/"+base.FullName()+"/pulls", &api.CreatePullRequestOption{
				Head:  head,
				Base:  "main",
				Title: "api from " + head,
			}).AddTokenAuth(token)
			resp := MakeRequest(t, req, status)
			if status != http.StatusCreated {
				return nil, resp.Body.String()
			}
			pr := &api.PullRequest{}
			DecodeJSON(t, resp, pr)
			return pr, ""
		}
		apiCreate := func(t *testing.T, token string, repo *repo_model.Repository, branch string, status int) *api.PullRequest {
			t.Helper()
			pr, _ := apiCreateHead(t, token, repo.FullName()+":"+branch, status)
			return pr
		}
		pushBranch := func(t *testing.T, repo *repo_model.Repository, pusher, branch string) {
			t.Helper()
			r := *u
			r.Path = repo.FullName() + ".git"
			r.User = url.UserPassword(pusher, userPassword)
			dir := t.TempDir()
			doGitClone(dir, &r)(t)
			doGitCreateBranch(dir, branch)(t)
			doGitAddSomeCommits(dir, branch)(t)
			doGitPushTestRepository(dir, "origin", branch)(t)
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

		t.Run("a fork of a fork into the root needs no setting", func(t *testing.T) {
			middleOwner, forker := forgery.CreateUser(t, nil), forgery.CreateUser(t, nil)
			middle, err := repo_service.ForkRepositoryAndUpdates(t.Context(), middleOwner, middleOwner, repo_service.ForkRepoOptions{BaseRepo: base, Name: "cross-middle"})
			require.NoError(t, err)
			fof, err := repo_service.ForkRepositoryAndUpdates(t.Context(), forker, forker, repo_service.ForkRepoOptions{BaseRepo: middle, Name: "cross-fof"})
			require.NoError(t, err)
			pushBranch(t, fof, forker.Name, "fof")
			pushBranch(t, fof, forker.Name, "fof-api")

			// a fork's branch without history in common with the base is still allowed, as before
			r := *u
			r.Path = fof.FullName() + ".git"
			r.User = url.UserPassword(forker.Name, userPassword)
			orphan := t.TempDir()
			doGitClone(orphan, &r)(t)
			doGitCheckoutBranch(orphan, "--orphan", "orphan")(t)
			require.NoError(t, os.WriteFile(filepath.Join(orphan, "orphan.txt"), []byte("orphan"), 0o644))
			require.NoError(t, git.AddChanges(orphan, true))
			signature := git.Signature{Email: "test@test.test", Name: "test"}
			require.NoError(t, git.CommitChanges(orphan, git.CommitChangesOptions{Committer: &signature, Author: &signature, Message: "orphan"}))
			doGitPushTestRepository(orphan, "origin", "orphan")(t)

			forkerSession := loginUser(t, forker.Name)
			link := webPost(t, forkerSession, comparePath(fof, "fof"), map[string]string{"title": "fork of a fork", "allow_maintainer_edit": "on"}, http.StatusOK)
			require.Regexp(t, "^/"+base.FullName()+"/pulls/[0-9]+$", link)
			forkerToken := getTokenForLoggedInUser(t, forkerSession, auth_model.AccessTokenScopeWriteRepository)
			apiCreate(t, forkerToken, fof, "fof-api", http.StatusCreated)
			apiCreate(t, forkerToken, fof, "orphan", http.StatusCreated)

			pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: base.ID, HeadRepoID: fof.ID, HeadBranch: "fof"})
			assert.True(t, pr.AllowMaintainerEdit)
			maintainer := forgery.CreateUser(t, nil)
			require.NoError(t, repo_module.AddCollaborator(t.Context(), base, maintainer, perm.AccessModeWrite))
			canEdit := func() bool {
				headPerm, err := access_model.GetUserRepoPermission(t.Context(), fof, maintainer)
				require.NoError(t, err)
				return issues_model.CanMaintainerWriteToBranch(t.Context(), headPerm, "fof", maintainer, access_model.GetUserRepoPermission)
			}
			assert.True(t, canEdit(), "maintainer edits as for any fork")

			// deleting the middle of the chain cuts it (fork_id = 0), which doesn't take the maintainer edits away
			require.NoError(t, repo_service.DeleteRepository(t.Context(), middleOwner, middle, false))
			fof = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: fof.ID})
			require.Zero(t, fof.ForkID)
			assert.True(t, canEdit())
		})

		// an organization owner turns it on, recorded in the audit log
		since := auditMaxID(t)
		t.Cleanup(func() {
			require.NoError(t, user_model.DeleteUserSetting(db.DefaultContext, org.ID, pull_service.OrgAllowCrossRepoPullsKey))
		})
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

		t.Run("picker queries don't grow with the organization's repositories", func(t *testing.T) {
			picker := func() {
				session.MakeRequest(t, NewRequest(t, "GET", "/"+base.FullName()+"/compare/main...main"), http.StatusOK)
			}
			before := stableQueryCount(t, picker)
			for i := range 5 {
				r := forgery.CreateRepository(t, org, &forgery.CreateRepositoryOptions{Name: fmt.Sprintf("cross-count-%d", i)})
				_, err := db.Exec(t.Context(), "UPDATE repository SET is_empty = ? WHERE id = ?", false, r.ID)
				require.NoError(t, err)
			}
			assert.Contains(t, session.MakeRequest(t, NewRequest(t, "GET", "/"+base.FullName()+"/compare/main...main"), http.StatusOK).Body.String(), org.Name+"/cross-count-4:")
			assert.Equal(t, before, stableQueryCount(t, picker))
		})

		t.Run("a hidden head repository answers like a missing one", func(t *testing.T) {
			stranger := forgery.CreateUser(t, nil)
			strangerToken := getTokenForLoggedInUser(t, loginUser(t, stranger.Name), auth_model.AccessTokenScopeWriteRepository)
			publicOnly := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopePublicOnly)
			_, missing := apiCreateHead(t, strangerToken, org.Name+"/cross-missing:feature", http.StatusNotFound)
			_, hiddenBody := apiCreateHead(t, strangerToken, hidden.FullName()+":feature", http.StatusNotFound)
			assert.Equal(t, missing, hiddenBody)
			_, ownerMissing := apiCreateHead(t, publicOnly, org.Name+"/cross-missing:feature", http.StatusNotFound)
			_, publicOnlyBody := apiCreateHead(t, publicOnly, hidden.FullName()+":feature", http.StatusNotFound)
			assert.Equal(t, ownerMissing, publicOnlyBody, "a public-only token can't name a private head")

			compare := func(head string) string {
				resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/"+base.FullName()+"/compare/main..."+head).AddTokenAuth(strangerToken), http.StatusNotFound)
				return resp.Body.String()
			}
			assert.Equal(t, compare(org.Name+"/cross-missing:feature"), compare(hidden.FullName()+":feature"))
		})

		t.Run("a private head into a public base needs write access to the head", func(t *testing.T) {
			reader := forgery.CreateUser(t, nil)
			require.NoError(t, repo_module.AddCollaborator(t.Context(), hidden, reader, perm.AccessModeRead))
			readerSession := loginUser(t, reader.Name)
			readerToken := getTokenForLoggedInUser(t, readerSession, auth_model.AccessTokenScopeWriteRepository)
			assert.Equal(t, string(locale.Tr("repo.pulls.cross_repo_exposes")), webCreate(t, readerSession, hidden, "feature", http.StatusBadRequest))
			_, body := apiCreateHead(t, readerToken, hidden.FullName()+":feature", http.StatusUnprocessableEntity)
			assert.Contains(t, body, "less visible than the base repository")
			resp := readerSession.MakeRequest(t, NewRequest(t, "GET", "/"+base.FullName()+"/compare/main...main"), http.StatusOK)
			assert.NotContains(t, resp.Body.String(), hidden.FullName()+":main", "not offered in the picker")
		})

		t.Run("picker lists only repositories whose code the user can read", func(t *testing.T) {
			issuesOnly, stranger := forgery.CreateUser(t, nil), forgery.CreateUser(t, nil)
			team := forgery.CreateTeam(t, organization.OrgFromUser(org), &forgery.CreateTeamOptions{Mode: perm.AccessModeRead, Members: []*user_model.User{issuesOnly}})
			_, err := db.Exec(t.Context(), "DELETE FROM team_unit WHERE team_id = ? AND type <> ?", team.ID, unit.TypeIssues)
			require.NoError(t, err)
			_, err = db.Exec(t.Context(), "UPDATE team SET includes_all_repositories = ? WHERE id = ?", false, team.ID)
			require.NoError(t, err)
			team.IncludesAllRepositories = false
			require.NoError(t, org_service.TeamAddRepository(t.Context(), team, hidden))
			for _, user := range []*user_model.User{issuesOnly, stranger} {
				resp := loginUser(t, user.Name).MakeRequest(t, NewRequest(t, "GET", "/"+base.FullName()+"/compare/main...main"), http.StatusOK)
				body := resp.Body.String()
				assert.Contains(t, body, head.FullName()+":main", user.Name)
				assert.NotContains(t, body, hidden.FullName()+":main", user.Name)
			}
		})

		t.Run("across organizations", func(t *testing.T) {
			other := forgery.CreateOrganisation(t, owner)
			otherRepo := forgery.CreateRepository(t, other.AsUser(), &forgery.CreateRepositoryOptions{Name: "cross-other-org"})
			doGitAddRemote(dst, "otherorg", remote(otherRepo))(t)
			doGitPushTestRepository(dst, "otherorg", "main")(t)
			doGitPushTestRepository(dst, "otherorg", "feature")(t)

			apiCreate(t, token, otherRepo, "feature", http.StatusUnprocessableEntity) // the site doesn't allow it
			defer test.MockVariableValue(&setting.Repository.PullRequest.AllowCrossRepoAcrossOrgs, true)()
			apiCreate(t, token, otherRepo, "feature", http.StatusUnprocessableEntity) // the other organization doesn't
			require.NoError(t, pull_service.SetOrgAllowCrossRepoPulls(t.Context(), other.AsUser(), true))
			pr := apiCreate(t, token, otherRepo, "feature", http.StatusCreated)
			assert.Equal(t, otherRepo.ID, pr.Head.RepoID)
		})

		t.Run("head in a project", func(t *testing.T) {
			inProject := forgery.CreateRepository(t, org, &forgery.CreateRepositoryOptions{Name: "cross-in-project"})
			doGitAddRemote(dst, "inproject", remote(inProject))(t)
			doGitPushTestRepository(dst, "inproject", "main")(t)
			doGitPushTestRepository(dst, "inproject", "feature")(t)
			doGitPushTestRepository(dst, "inproject", "feature2")(t)
			group, err := repo_model.CreateRepoGroup(t.Context(), org, "crossproj", "")
			require.NoError(t, err)
			admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
			require.NoError(t, repo_service.MoveRepository(t.Context(), admin, inProject, group.ID))
			inProject = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: inProject.ID})
			require.Equal(t, org.Name+"/crossproj/"+inProject.Name, inProject.FullName())

			pr, _ := apiCreateHead(t, token, inProject.FullName()+":feature", http.StatusCreated)
			assert.Equal(t, inProject.ID, pr.Head.RepoID)
			link := webPost(t, session, comparePath(inProject, "feature2"), map[string]string{"title": "in a project", "allow_maintainer_edit": "on"}, http.StatusOK)
			assert.Regexp(t, "^/"+base.FullName()+"/pulls/[0-9]+$", link)
			assert.False(t, unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{HeadRepoID: inProject.ID, HeadBranch: "feature2"}).AllowMaintainerEdit,
				"no maintainer edits outside a fork family")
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

			// the base's "always delete" doesn't reach a head repository outside its fork family
			require.NoError(t, branchworkflow.SetOrg(t.Context(), org, repo_model.DeleteBranchAlways, false))
			defer func() {
				require.NoError(t, branchworkflow.SetOrg(t.Context(), org, repo_model.DeleteBranchInherit, false))
			}()
			page := session.MakeRequest(t, NewRequest(t, "GET", "/"+base.FullName()+"/pulls/"+merged), http.StatusOK).Body.String()
			assert.Regexp(t, `'deleteBranchForced':\s*false\s*,`, page, "the merge box doesn't force it either")
			assert.Regexp(t, `'defaultDeleteBranchAfterMerge':\s*false\s*,`, page)
			testPullMerge(t, session, org.Name, base.Name, merged, repo_model.MergeStyleMerge, false)
			branch, err := git_model.GetBranch(t.Context(), head.ID, "feature")
			require.NoError(t, err)
			assert.False(t, branch.IsDeleted)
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
			// outside a fork family they can't be turned on, by the service or the API
			require.ErrorIs(t, pull_service.SetAllowEdits(t.Context(), owner, pr, true), pull_service.ErrUserHasNoPermissionForAction)
			allow := true
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/repos/%s/pulls/%d", base.FullName(), apiPR.Index), &api.EditPullRequestOption{Title: "renamed", AllowMaintainerEdit: &allow}).AddTokenAuth(token), http.StatusForbidden)
			assert.False(t, unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: apiPR.ID}).AllowMaintainerEdit)
			assert.Equal(t, apiPR.Title, unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: pr.IssueID}).Title, "refused before any write")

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
