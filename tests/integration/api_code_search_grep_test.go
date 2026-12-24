// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	perm_model "forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/gitrepo"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/routers"
	api_repo "forgejo.org/routers/api/v1/repo"
	"forgejo.org/services/codesearch"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const grepFixture = "func OnlyOnGrepDev() {}\n-P marker\n--open-files-in-pager=x\n"

// grepSearch asks the code search API of a repository and returns the results, nil unless 200.
func grepSearch(t *testing.T, token, repo string, params url.Values, status int) []api.CodeSearchResult {
	t.Helper()
	req := NewRequest(t, "GET", "/api/v1/repos/"+repo+"/search/code?"+params.Encode())
	if token != "" {
		req.AddTokenAuth(token)
	}
	resp := MakeRequest(t, req, status)
	if status != http.StatusOK {
		return nil
	}
	var results []api.CodeSearchResult
	DecodeJSON(t, resp, &results)
	return results
}

func totalCount(t *testing.T, header string) int {
	t.Helper()
	n, err := strconv.Atoi(header)
	require.NoError(t, err)
	return n
}

func TestAPIRepoCodeSearchAtRef(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, false)() // git grep needs no index

	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	repo, err := repo_model.GetRepositoryByOwnerAndName(db.DefaultContext, "user2", "repo1")
	require.NoError(t, err)
	newBranchFile(t, user, repo, repo.DefaultBranch, "grepdev", "grep_only.go", grepFixture)
	gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
	require.NoError(t, err)
	defer gitRepo.Close()
	commitID, err := gitRepo.GetBranchCommitID("grepdev")
	require.NoError(t, err)

	token := getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository)
	search := func(q, ref string, status int, kv ...string) []api.CodeSearchResult {
		t.Helper()
		v := url.Values{"q": {q}, "ref": {ref}}
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return grepSearch(t, token, "user2/repo1", v, status)
	}

	t.Run("refs", func(t *testing.T) {
		got := search("OnlyOnGrepDev", "grepdev", http.StatusOK)
		require.Len(t, got, 1)
		assert.Equal(t, "grep_only.go", got[0].Filename)
		assert.Equal(t, commitID, got[0].CommitID)
		assert.Equal(t, []int{1}, got[0].LineNumbers)
		assert.Equal(t, []string{"func OnlyOnGrepDev() {}"}, got[0].Lines)

		assert.Len(t, search("OnlyOnGrepDev", commitID, http.StatusOK), 1)
		assert.Len(t, search("OnlyOnGrepDev", commitID[:10], http.StatusOK), 1)
		assert.Empty(t, search("OnlyOnGrepDev", "master", http.StatusOK))
		assert.Empty(t, search("OnlyOnGrepDev", "v1.1", http.StatusOK)) // a tag
	})

	t.Run("refs that don't exist", func(t *testing.T) {
		for _, ref := range []string{"nosuchbranch", "-P", "--open-files-in-pager=touch /tmp/x", "--output=/tmp/x", "grepdev~1", "grepdev:grep_only.go", "HEAD@{1}", "grepdev\nmaster", "0000000000"} {
			search("OnlyOnGrepDev", ref, http.StatusNotFound)
		}
	})

	t.Run("patterns that look like options", func(t *testing.T) {
		for _, mode := range []string{"exact", "union", "regex"} {
			for _, q := range []string{"-P", "--open-files-in-pager=x"} {
				got := search(q, "grepdev", http.StatusOK, "mode", mode)
				require.Len(t, got, 1, "%s %s", mode, q)
				assert.Equal(t, "grep_only.go", got[0].Filename)
			}
		}
	})

	t.Run("modes", func(t *testing.T) {
		assert.Len(t, search("Only(On|Off)GrepDev", "grepdev", http.StatusOK, "mode", "regex"), 1)
		assert.Empty(t, search("Only(On|Off)GrepDev", "grepdev", http.StatusOK)) // exact by default
		assert.Len(t, search("nothing OnlyOnGrepDev", "grepdev", http.StatusOK, "mode", "union"), 1)
		search("(", "grepdev", http.StatusUnprocessableEntity, "mode", "regex")
		search("a", "grepdev", http.StatusUnprocessableEntity, "mode", "fuzzy")
		search("a", "grepdev", http.StatusUnprocessableEntity, "mode", "bogus")
		search("a", "grepdev", http.StatusUnprocessableEntity, "branch", "all")
		search("", "grepdev", http.StatusUnprocessableEntity)
		search(strings.Repeat("a", 257), "grepdev", http.StatusUnprocessableEntity)
	})

	t.Run("pages", func(t *testing.T) {
		all := search("e", "grepdev", http.StatusOK)
		require.Greater(t, len(all), 1)
		req := NewRequest(t, "GET", "/api/v1/repos/user2/repo1/search/code?q=e&ref=grepdev&limit=1&page=2").AddTokenAuth(token)
		resp := MakeRequest(t, req, http.StatusOK)
		assert.Equal(t, len(all), totalCount(t, resp.Header().Get("X-Total-Count")))
		var page []api.CodeSearchResult
		DecodeJSON(t, resp, &page)
		require.Len(t, page, 1)
		assert.Equal(t, all[1].Filename, page[0].Filename)
	})

	t.Run("incomplete", func(t *testing.T) {
		req := NewRequest(t, "GET", "/api/v1/repos/user2/repo1/search/code?q=e&ref=grepdev").AddTokenAuth(token)
		assert.Empty(t, MakeRequest(t, req, http.StatusOK).Header().Get("X-Search-Incomplete"))

		defer test.MockVariableValue(&api_repo.GrepMaxFiles, 1)()
		resp := MakeRequest(t, req, http.StatusOK)
		assert.Equal(t, "true", resp.Header().Get("X-Search-Incomplete"))
		assert.Equal(t, 1, totalCount(t, resp.Header().Get("X-Total-Count")))
	})

	t.Run("private repository", func(t *testing.T) {
		v := url.Values{"q": {"a"}, "ref": {"master"}}
		grepSearch(t, token, "user2/repo2", v, http.StatusOK)
		grepSearch(t, "", "user2/repo2", v, http.StatusNotFound)
		grepSearch(t, getUserToken(t, "user4", auth_model.AccessTokenScopeReadRepository), "user2/repo2", v, http.StatusNotFound)
		public := getUserToken(t, "user2", auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeReadRepository)
		grepSearch(t, public, "user2/repo2", v, http.StatusNotFound)
		// a missing ref of a hidden repository answers like a missing repository
		grepSearch(t, "", "user2/repo2", url.Values{"q": {"a"}, "ref": {"nosuchbranch"}}, http.StatusNotFound)
	})
}

func TestRepoSearchAtRef(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	defer test.MockVariableValue(&testWebRoutes, routers.NormalRoutes())()

	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	repo, err := repo_model.GetRepositoryByOwnerAndName(db.DefaultContext, "user2", "repo1")
	require.NoError(t, err)
	newBranchFile(t, user, repo, repo.DefaultBranch, "grepdev", "grep_only.go", grepFixture)
	gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
	require.NoError(t, err)
	defer gitRepo.Close()
	commitID, err := gitRepo.GetBranchCommitID("grepdev")
	require.NoError(t, err)

	// the branch isn't indexed, but a search at it is exact
	for _, p := range []string{"/search/branch/grepdev", "/search/commit/" + commitID} {
		resp := MakeRequest(t, NewRequest(t, "GET", "/user2/repo1"+p+"?q=OnlyOnGrepDev"), http.StatusOK)
		assert.Contains(t, resp.Body.String(), "grep_only.go", p)
	}

	// a branch and a tag of the same name: the branch page searches the branch's commit
	newBranchFile(t, user, repo, repo.DefaultBranch, "amb", "amb_branch.go", "func OnlyOnAmbBranch() {}")
	require.NoError(t, gitRepo.CreateTag("amb", repo.DefaultBranch))
	for q, want := range map[string]bool{"OnlyOnAmbBranch": true, "NothingAnywhere": false} {
		resp := MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/search/branch/amb?q="+q), http.StatusOK)
		assert.Equal(t, want, strings.Contains(resp.Body.String(), "amb_branch.go"), q)
	}
	resp := MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/search/tag/amb?q=OnlyOnAmbBranch"), http.StatusOK)
	assert.NotContains(t, resp.Body.String(), "amb_branch.go")
	resp = MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/search/branch/grepdev?q=(&mode=regexp"), http.StatusOK)
	assert.Contains(t, resp.Body.String(), "not a valid regular expression")
	MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/search/branch/nosuchbranch?q=a"), http.StatusNotFound)
	MakeRequest(t, NewRequest(t, "GET", "/user2/repo2/search/branch/master?q=a"), http.StatusNotFound)
}

func TestAPISearchCodeAll(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	codesearch.ReadableCache.Purge() // a set an earlier test cached may miss a repository
	t.Cleanup(codesearch.ReadableCache.Purge)

	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	for _, name := range []string{"repo1", "repo2"} { // public, private
		repo, err := repo_model.GetRepositoryByOwnerAndName(db.DefaultContext, "user2", name)
		require.NoError(t, err)
		newBranchFile(t, user, repo, repo.DefaultBranch, repo.DefaultBranch, "needle.go", "func CrossRepoNeedle() {}")
		code_indexer.UpdateRepoIndexer(repo)
	}

	search := func(token, q string, status int) ([]string, int) {
		t.Helper()
		req := NewRequest(t, "GET", "/api/v1/search/code?q="+url.QueryEscape(q))
		if token != "" {
			req.AddTokenAuth(token)
		}
		resp := MakeRequest(t, req, status)
		if status != http.StatusOK {
			return nil, 0
		}
		var results []api.CodeSearchResult
		DecodeJSON(t, resp, &results)
		repos := []string{}
		for _, r := range results {
			assert.Equal(t, "needle.go", r.Filename)
			repos = append(repos, r.Repository)
		}
		return repos, totalCount(t, resp.Header().Get("X-Total-Count"))
	}

	owner := getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository)
	repos, total := search(owner, "CrossRepoNeedle", http.StatusOK)
	assert.ElementsMatch(t, []string{"user2/repo1", "user2/repo2"}, repos)
	assert.Equal(t, 2, total)

	// the private repository is left out, also from the count
	for name, token := range map[string]string{
		"anonymous":         "",
		"another user":      getUserToken(t, "user4", auth_model.AccessTokenScopeReadRepository),
		"public-only token": getUserToken(t, "user2", auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeReadRepository),
	} {
		repos, total := search(token, "CrossRepoNeedle", http.StatusOK)
		assert.Equal(t, []string{"user2/repo1"}, repos, name)
		assert.Equal(t, 1, total, name)
	}

	MakeRequest(t, NewRequest(t, "GET", "/api/v1/search/code?q=a").AddTokenAuth(getUserToken(t, "user2", auth_model.AccessTokenScopeReadUser)), http.StatusForbidden)

	// the total and the pages count only what is returned
	req := NewRequest(t, "GET", "/api/v1/search/code?q=CrossRepoNeedle&limit=1&page=2").AddTokenAuth(owner)
	resp := MakeRequest(t, req, http.StatusOK)
	var page []api.CodeSearchResult
	DecodeJSON(t, resp, &page)
	assert.Len(t, page, 1)
	assert.Equal(t, 2, totalCount(t, resp.Header().Get("X-Total-Count")))
	assert.NotContains(t, resp.Header().Get("Link"), `rel="next"`)

	t.Run("token limited to repositories", func(t *testing.T) {
		scope, err := auth_model.AccessTokenScope("read:repository").Normalize()
		require.NoError(t, err)
		specific := &auth_model.AccessToken{Name: "cs-specific", UID: 2, Scope: scope}
		resources := []*auth_model.AccessTokenResourceRepo{{RepoID: 1}} // user2/repo1, the public one
		require.NoError(t, auth_model.NewAccessToken(audit_model.WithSystem(t.Context(), "test"), specific, resources))
		t.Cleanup(func() {
			unittest.AssertSuccessfulDelete(t, &auth_model.AccessTokenResourceRepo{ID: resources[0].ID})
			unittest.AssertSuccessfulDelete(t, &auth_model.AccessToken{ID: specific.ID})
		})
		repos, total := search(specific.Token, "CrossRepoNeedle", http.StatusOK)
		assert.Equal(t, []string{"user2/repo1"}, repos)
		assert.Equal(t, 1, total)

		// a site admin reads every repository, but not through a public-only token
		repos, total = search(getUserToken(t, "user1", auth_model.AccessTokenScopeReadRepository), "CrossRepoNeedle", http.StatusOK)
		assert.ElementsMatch(t, []string{"user2/repo1", "user2/repo2"}, repos)
		assert.Equal(t, 2, total)
		repos, total = search(getUserToken(t, "user1", auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeReadRepository), "CrossRepoNeedle", http.StatusOK)
		assert.Equal(t, []string{"user2/repo1"}, repos)
		assert.Equal(t, 1, total)
	})

	t.Run("tokens of a repository, project, organization or job", func(t *testing.T) {
		repoToken := &auth_model.AccessToken{
			Name: "cs-token", OwnerType: auth_model.AccessTokenOwnerRepo, OwnerID: 2, Mode: perm_model.AccessModeRead,
			Scope: "read:repository", ResourceAllRepos: true, CreatorID: 2,
		}
		require.NoError(t, auth_model.NewAccessToken(audit_model.WithSystem(db.DefaultContext, "test"), repoToken, nil))

		task := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
		original := *task
		t.Cleanup(func() {
			require.NoError(t, actions_model.UpdateTask(context.Background(), &original, "token_salt", "token_hash", "token_last_eight"))
		})
		task.GenerateToken()
		require.NoError(t, actions_model.UpdateTask(t.Context(), task, "token", "token_salt", "token_hash", "token_last_eight"))

		for _, token := range []string{repoToken.Token, task.Token} {
			MakeRequest(t, NewRequest(t, "GET", "/api/v1/search/code?q=CrossRepoNeedle").AddTokenAuth(token), http.StatusForbidden)
		}
		// one repository at a time still works: repository 2 is the private user2/repo2
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/repo2/search/code?q=CrossRepoNeedle&ref=master").AddTokenAuth(repoToken.Token), http.StatusOK)
	})

	t.Run("code unit off", func(t *testing.T) {
		repo1, err := repo_model.GetRepositoryByOwnerAndName(db.DefaultContext, "user2", "repo1")
		require.NoError(t, err)
		require.NoError(t, repo_service.UpdateRepositoryUnits(db.DefaultContext, repo1, nil, []unit.Type{unit.TypeCode}))
		// the index still holds the file; neither the results nor the count reveal it
		repos, total := search("", "CrossRepoNeedle", http.StatusOK)
		assert.Empty(t, repos)
		assert.Zero(t, total)
		repos, total = search(owner, "CrossRepoNeedle", http.StatusOK)
		assert.Equal(t, []string{"user2/repo2"}, repos)
		assert.Equal(t, 1, total)
	})
	search(owner, "", http.StatusUnprocessableEntity)
	MakeRequest(t, NewRequest(t, "GET", "/api/v1/search/code?q=a&mode=bogus").AddTokenAuth(owner), http.StatusUnprocessableEntity)

	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, false)()
	search(owner, "CrossRepoNeedle", http.StatusServiceUnavailable)
}
