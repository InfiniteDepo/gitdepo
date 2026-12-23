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
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	migrations_allowlist "forgejo.org/services/migrations/allowlist"
	repo_service "forgejo.org/services/repository"
	user_service "forgejo.org/services/user"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A repository whose recorded location isn't <owner>/<name>.git (the by-id layout) works for everything that uses
// its git data, and renames of it, its owner or its project never move it; the legacy layout keeps following the
// names as before.
func TestRepoStorageLocation(t *testing.T) {
	// Not using MockVariableValue due to need to undo `migrations_allowlist.Init()`
	prevDomains, prevLocal := setting.Migrations.AllowedDomains, setting.Migrations.AllowLocalNetworks
	setting.Migrations.AllowedDomains, setting.Migrations.AllowLocalNetworks = "localhost", true
	migrations_allowlist.Init()
	defer func() {
		setting.Migrations.AllowedDomains, setting.Migrations.AllowLocalNetworks = prevDomains, prevLocal
		migrations_allowlist.Init()
	}()
	defer test.MockVariableValue(&setting.Mirror.Enabled, true)()
	defer test.MockVariableValue(&setting.Migrations.AllowUnencrypted, true)()

	for _, layout := range []string{setting.RepoStorageLegacy, setting.RepoStorageByID} {
		t.Run(layout, func(t *testing.T) {
			defer test.MockVariableValue(&setting.RepoStorage.Layout, layout)()
			onApplicationRun(t, func(t *testing.T, u *url.URL) {
				testRepoStorageLocation(t, u, layout == setting.RepoStorageByID)
			})
		})
	}
}

func testRepoStorageLocation(t *testing.T, u *url.URL, byID bool) {
	ctx := audit_model.WithSystem(t.Context(), "test")
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	session := loginUser(t, "user2")
	token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeAll)
	withToken := func(p string) *url.URL {
		c := *u
		c.Path = p
		c.User = url.UserPassword("user2", token)
		return &c
	}
	reload := func(id int64) *repo_model.Repository {
		return unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: id})
	}
	headOf := func(dir string) string {
		head, _, err := git.NewCommand(t.Context(), "rev-parse", "HEAD").RunStdString(&git.RunOpts{Dir: dir})
		require.NoError(t, err)
		return strings.TrimSpace(head)
	}

	// where each repository of the test is now: by-id never changes, legacy follows the names
	firstPath := map[int64]string{}
	checkLocation := func(t *testing.T, id int64, share string) *repo_model.Repository {
		t.Helper()
		repo := reload(id)
		if byID {
			assert.Equal(t, share, repo.StorageShare)
			assert.Equal(t, fmt.Sprintf("%d.git", repo.ID), repo.StorageFolder)
			assert.Equal(t, filepath.Join(setting.RepoSharesRoot(), share, repo.StorageFolder), repo.RepoPath())
			if p, ok := firstPath[id]; ok {
				assert.Equal(t, p, repo.RepoPath(), "the data never moves")
			}
			assert.NoDirExists(t, repo_model.GroupRepoPath(repo.OwnerName, repo.GroupName, repo.Name))
		} else {
			assert.Empty(t, repo.StorageShare)
			assert.Equal(t, strings.ToLower(repo.FullName())+".git", repo.StorageFolder)
			assert.Equal(t, filepath.Join(setting.RepoRootPath, filepath.FromSlash(repo.StorageFolder)), repo.RepoPath())
		}
		firstPath[id] = repo.RepoPath()
		gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
		require.NoError(t, err)
		defer gitRepo.Close()
		_, err = gitRepo.GetBranchCommit(repo.DefaultBranch)
		require.NoError(t, err)
		return repo
	}

	checkEmptyLocation := func(t *testing.T, id int64, share string) *repo_model.Repository {
		t.Helper()
		repo := reload(id)
		if byID {
			assert.Equal(t, share, repo.StorageShare)
			assert.Equal(t, fmt.Sprintf("%d.git", repo.ID), repo.StorageFolder)
		} else {
			assert.Empty(t, repo.StorageShare)
			assert.Equal(t, strings.ToLower(repo.FullName())+".git", repo.StorageFolder)
		}
		assert.DirExists(t, repo.RepoPath())
		return repo
	}

	var sha string
	repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
		Name: "stor", Files: forgery.MapFS{"README.md": forgery.MapFile("# stor"), "docs.md": forgery.MapFile("hello")}, LatestSha: &sha, DefaultBranch: "main",
	})
	checkLocation(t, repo.ID, "u-2")

	group, err := repo_model.CreateRepoGroup(ctx, org3, "proj", "")
	require.NoError(t, err)
	orgRepo, err := repo_service.CreateRepository(ctx, admin, org3, repo_service.CreateRepoOptions{Name: "direct", AutoInit: true, Readme: "Default"})
	require.NoError(t, err)
	checkLocation(t, orgRepo.ID, "o-3-direct")
	projRepo, err := repo_service.CreateRepository(ctx, admin, org3, repo_service.CreateRepoOptions{Name: "inproj", GroupID: group.ID, AutoInit: true, Readme: "Default"})
	require.NoError(t, err)
	checkLocation(t, projRepo.ID, fmt.Sprintf("p-%d", group.ID))

	dir := t.TempDir()
	t.Run("clone and push", func(t *testing.T) {
		doGitClone(dir, withToken("/user2/stor.git"))(t)
		doGitAddSomeCommits(dir, "main")(t)
		doGitPushTestRepository(dir, "origin", "main")(t)
		assert.Equal(t, headOf(dir), branchCommit(t, repo.ID), "post-receive found the repository")
	})

	t.Run("push to create over SSH", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Repository.EnablePushCreateUser, true)()

		// serv hands cmd/serv the new repository's location, not the legacy path of its names
		results, extra := private.ServCommand(t.Context(), 1, "user2", "servcreated", perm.AccessModeWrite, "", "git-receive-pack")
		require.NoError(t, extra.Error)
		created := checkEmptyLocation(t, results.RepoID, "u-2")
		assert.Equal(t, created.StorageShare, results.StorageShare)
		assert.Equal(t, created.StorageFolder, results.StorageFolder)

		withKeyFile(t, "storage-location", func(keyFile string) {
			apiCtx := NewAPITestContext(t, "user2", "sshcreated", auth_model.AccessTokenScopeWriteUser)
			doAPICreateUserKey(apiCtx, "storage-location", keyFile)(t)
			pushDir := t.TempDir()
			doGitInitTestRepository(pushDir, git.Sha1ObjectFormat)(t)
			doGitAddRemote(pushDir, "origin", createSSHUrl("user2/sshcreated.git", u))(t)
			doGitPushTestRepository(pushDir, "origin", "master")(t)
			sshRepo, err := repo_model.GetRepositoryByOwnerAndName(t.Context(), "user2", "sshcreated")
			require.NoError(t, err)
			assert.False(t, sshRepo.IsEmpty)
			checkLocation(t, sshRepo.ID, "u-2")
			branch, err := git_model.GetBranch(t.Context(), sshRepo.ID, "master")
			require.NoError(t, err)
			assert.Equal(t, headOf(pushDir), branch.CommitID)
		})
	})

	t.Run("web view", func(t *testing.T) {
		resp := session.MakeRequest(t, NewRequest(t, "GET", "/user2/stor/src/branch/main/docs.md"), http.StatusOK)
		assert.Contains(t, resp.Body.String(), "hello")
		session.MakeRequest(t, NewRequest(t, "GET", "/user2/stor/commit/"+headOf(dir)), http.StatusOK)
	})

	t.Run("wiki", func(t *testing.T) {
		session.MakeRequest(t, NewRequestWithValues(t, "POST", "/user2/stor/wiki?action=_new", map[string]string{
			"title": "Home", "content": "wiki of a stored repository",
		}), http.StatusSeeOther)
		wikiDir := t.TempDir()
		require.NoError(t, git.Clone(t.Context(), withToken("/user2/stor.wiki.git").String(), wikiDir, git.CloneRepoOptions{}))
		content, err := os.ReadFile(path.Join(wikiDir, "Home.md"))
		require.NoError(t, err)
		assert.Equal(t, "wiki of a stored repository", string(content))
		assert.Equal(t, strings.TrimSuffix(reload(repo.ID).RepoPath(), ".git")+".wiki.git", reload(repo.ID).WikiPath())
		assert.DirExists(t, reload(repo.ID).WikiPath())
		session.MakeRequest(t, NewRequest(t, "GET", "/user2/stor/wiki/Home"), http.StatusOK)
	})

	t.Run("pull request merge", func(t *testing.T) {
		doGitCreateBranch(dir, "feature")(t)
		doGitAddSomeCommits(dir, "feature")(t)
		doGitPushTestRepository(dir, "origin", "feature")(t)
		apiCtx := NewAPITestContext(t, "user2", "stor", auth_model.AccessTokenScopeWriteRepository)
		pr, err := doAPICreatePullRequest(apiCtx, "user2", "stor", "main", "feature")(t)
		require.NoError(t, err)
		doAPIMergePullRequest(apiCtx, "user2", "stor", pr.Index)(t)
		assert.True(t, unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID}).HasMerged)
		sha = branchCommit(t, repo.ID)
		doGitCheckoutBranch(dir, "main")(t)
		_, _, err = git.NewCommand(t.Context(), "pull", "origin", "main").RunStdString(&git.RunOpts{Dir: dir})
		require.NoError(t, err)
		assert.Equal(t, sha, headOf(dir))
	})

	t.Run("archive", func(t *testing.T) {
		resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/stor/archive/main.zip").AddTokenAuth(token), http.StatusOK)
		assert.Equal(t, "application/zip", resp.Header().Get("Content-Type"))
		assert.NotEmpty(t, resp.Body.Bytes())
	})

	t.Run("fork", func(t *testing.T) {
		name, org := "storfork", org3.Name
		resp := MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/stor/forks", &api.CreateForkOption{
			Organization: &org, Name: &name,
		}).AddTokenAuth(token), http.StatusAccepted)
		var fork api.Repository
		DecodeJSON(t, resp, &fork)
		checkLocation(t, fork.ID, "o-3-direct")
		forkDir := t.TempDir()
		doGitClone(forkDir, withToken("/org3/storfork.git"))(t)
		assert.Equal(t, sha, headOf(forkDir))
	})

	t.Run("pull mirror", func(t *testing.T) {
		mirrorName := createPullMirrorViaAPI(t, reload(repo.ID), false)
		mirror := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerID: user2.ID, LowerName: mirrorName})
		checkLocation(t, mirror.ID, "u-2")
		verifyPullMirrorContents(t, mirrorName, sha)
		sha = changePullMirrorSource(t, reload(repo.ID), sha)
		triggerPullMirrorViaAPI(t, mirrorName)
		waitForPullMirror(t, mirrorName, sha)
	})

	t.Run("push mirror", func(t *testing.T) {
		target, err := repo_service.CreateRepositoryDirectly(db.DefaultContext, user2, user2, repo_service.CreateRepoOptions{Name: "stor-pushed"})
		require.NoError(t, err)
		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/stor/push_mirrors", &api.CreatePushMirrorOption{
			RemoteAddress: u.String() + "user2/stor-pushed", RemoteUsername: "user2", RemotePassword: userPassword, Interval: "0",
		}).AddTokenAuth(token), http.StatusOK)
		mirrors, _, err := repo_model.GetPushMirrorsByRepoID(db.DefaultContext, repo.ID, db.ListOptions{})
		require.NoError(t, err)
		require.Len(t, mirrors, 1)
		address, err := repo_model.GetPushMirrorRemoteAddress(reload(repo.ID).RepoPath(), mirrors[0].RemoteName)
		require.NoError(t, err)
		assert.Contains(t, address, "stor-pushed")
		assert.True(t, syncPushMirror(t, mirrors[0].ID))
		assert.Equal(t, sha, branchCommit(t, target.ID))
	})

	t.Run("renames", func(t *testing.T) {
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/repos/user2/stor", &api.EditRepoOption{Name: new("stor2")}).AddTokenAuth(token), http.StatusOK)
		checkLocation(t, repo.ID, "u-2")
		require.NoError(t, user_service.RenameUser(ctx, user2, "user2x"))
		checkLocation(t, repo.ID, "u-2")
		require.NoError(t, user_service.RenameUser(ctx, org3, "org3x"))
		require.NoError(t, repo_service.RenameRepoGroup(ctx, org3, group, "proj2"))
		checkLocation(t, orgRepo.ID, "o-3-direct")
		assert.Equal(t, "org3x/proj2/inproj", checkLocation(t, projRepo.ID, fmt.Sprintf("p-%d", group.ID)).FullName())

		// git and the web find every repository at its new names
		c := withToken("/user2x/stor2.git")
		c.User = url.UserPassword("user2x", token)
		cloneDir := t.TempDir()
		doGitClone(cloneDir, c)(t)
		assert.Equal(t, sha, headOf(cloneDir))
		doGitAddSomeCommits(cloneDir, "main")(t)
		doGitPushTestRepository(cloneDir, "origin", "main")(t)
		assert.Equal(t, headOf(cloneDir), branchCommit(t, repo.ID))
		session.MakeRequest(t, NewRequest(t, "GET", "/user2x/stor2/src/branch/main/docs.md"), http.StatusOK)
		session.MakeRequest(t, NewRequest(t, "GET", "/user2x/stor2/wiki/Home"), http.StatusOK)
		adminSession := loginUser(t, "user1")
		adminSession.MakeRequest(t, NewRequest(t, "GET", "/org3x/proj2/inproj/src/branch/"+projRepo.DefaultBranch+"/README.md"), http.StatusOK)
		adminSession.MakeRequest(t, NewRequest(t, "GET", "/org3x/storfork/src/branch/main/docs.md"), http.StatusOK)
	})
}
