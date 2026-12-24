// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	code_indexer "forgejo.org/modules/indexer/code"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/routers"
	"forgejo.org/services/codesearch"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const leakMarker = "HardeningMarker657"

// addLeakMarker commits a file holding leakMarker to the default branch of repo and indexes it.
func addLeakMarker(t *testing.T, repo *repo_model.Repository) {
	t.Helper()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	_, err := files_service.ChangeRepoFiles(git.DefaultContext, repo, admin, &files_service.ChangeRepoFilesOptions{
		Files:     []*files_service.ChangeRepoFile{{Operation: "create", TreePath: "leak657.go", ContentReader: strings.NewReader("package x\n\nfunc " + leakMarker + "() {}\n")}},
		OldBranch: repo.DefaultBranch,
		NewBranch: repo.DefaultBranch,
	})
	require.NoError(t, err)
	code_indexer.UpdateRepoIndexer(repo)
}

// Code search never shows, nor counts, a repository whose code the searcher can't read: a private repository, a
// repository in a project they can't see, a public repository with its Code unit off. Hidden equals missing.
func TestCodeSearchPermissions(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	defer test.MockVariableValue(&testWebRoutes, routers.NormalRoutes())()
	codesearch.ReadableCache.Purge()
	t.Cleanup(codesearch.ReadableCache.Purge)

	repo := func(id int64) *repo_model.Repository {
		return unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: id})
	}
	// repo1: user2, public. repo2: user2, private. repo4: user5, public, user29 (restricted) is a collaborator.
	// repo5: org3, made public here. repo3: org3, private, moved into the project "hidden" that only
	// the teams holding repo3 see. repo33: user2, public, Code unit turned off after indexing.
	project := createProjectForKeys(t, 3, "hidden")
	moveRepoForKeys(t, 3, project.ID)
	_, err := db.Exec(db.DefaultContext, "UPDATE repository SET is_private = ? WHERE id = 5", false)
	require.NoError(t, err)
	for _, id := range []int64{1, 2, 3, 4, 5, 33} {
		addLeakMarker(t, repo(id))
	}
	_, err = db.DeleteByBean(db.DefaultContext, &repo_model.RepoUnit{RepoID: 33, Type: unit.TypeCode})
	require.NoError(t, err)

	search := func(t *testing.T, doer *user_model.User, ownerID int64, mode code_indexer.SearchMode, keyword string) []int64 {
		t.Helper()
		total, results, langs, repos, err := codesearch.Search(t.Context(), doer, ownerID, nil, &code_indexer.SearchOptions{
			Keyword:   keyword,
			Mode:      mode,
			Paginator: &db.ListOptions{Page: 1, PageSize: 50},
		})
		require.NoError(t, err)
		var ids []int64
		for _, r := range results {
			require.Contains(t, repos, r.RepoID)
			ids = append(ids, r.RepoID)
		}
		slices.Sort(ids)
		assert.Equal(t, len(ids), total, "the total counts a hidden repository")
		langCount := 0
		for _, l := range langs {
			langCount += l.Count
		}
		assert.Equal(t, len(ids), langCount, "the language counts count a hidden repository")
		return ids
	}
	user := func(id int64) *user_model.User {
		if id == 0 {
			return nil
		}
		return unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: id})
	}

	for _, c := range []struct {
		name          string
		doer          int64
		all, org3Only []int64
	}{
		{"anonymous", 0, []int64{1, 4, 5}, []int64{5}},
		{"org member without the project", 15, []int64{1, 4, 5}, []int64{5}},
		{"restricted", 29, []int64{4}, nil},
		{"owner", 2, []int64{1, 2, 3, 4, 5}, []int64{3, 5}},
		{"site admin", 1, []int64{1, 2, 3, 4, 5}, []int64{3, 5}},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.all, search(t, user(c.doer), 0, code_indexer.SearchModeExact, leakMarker))
			assert.Equal(t, c.org3Only, search(t, user(c.doer), 3, code_indexer.SearchModeExact, leakMarker))
			assert.Equal(t, c.all, search(t, user(c.doer), 0, code_indexer.SearchModeUnion, leakMarker))
		})
	}

	// the pages: anonymous and a member see the same repositories, and a page count of their own
	t.Run("web", func(t *testing.T) {
		resultRepos := func(t *testing.T, session *TestSession, path string) []string {
			t.Helper()
			req := NewRequest(t, "GET", path+"?q="+url.QueryEscape(leakMarker)+"&mode=exact")
			var resp *httptest.ResponseRecorder
			if session == nil {
				resp = MakeRequest(t, req, http.StatusOK)
			} else {
				resp = session.MakeRequest(t, req, http.StatusOK)
			}
			body := resp.Body.String()
			var names []string
			NewHTMLParser(t, resp.Body).Find(".repo-search-result summary a[rel=nofollow]:not(.button)").Each(func(_ int, sel *goquery.Selection) {
				names = append(names, sel.Text())
			})
			for _, hidden := range []string{"/user2/repo2/", "/org3/hidden/repo3", "/org3/repo3", "/user2/utf8/"} {
				assert.NotContains(t, body, hidden)
			}
			return names
		}
		assert.Len(t, resultRepos(t, nil, "/explore/code"), 3)
		assert.Len(t, resultRepos(t, loginUser(t, "user15"), "/explore/code"), 3)
		assert.Len(t, resultRepos(t, nil, "/org3/-/code"), 1)
		assert.Len(t, resultRepos(t, loginUser(t, "user29"), "/explore/code"), 1)
	})

	// a token identity reads only what its token covers, never public repositories; the Actions user reads nothing
	t.Run("token identities", func(t *testing.T) {
		newToken := func(ownerType auth_model.AccessTokenOwnerType, ownerID, groupID int64, hash string) *user_model.User {
			tok := &auth_model.AccessToken{
				Name: hash, OwnerType: ownerType, OwnerID: ownerID, GroupID: groupID, Mode: perm.AccessModeRead,
				Scope: auth_model.AccessTokenScopeReadRepository, ResourceAllRepos: true, TokenHash: hash,
			}
			require.NoError(t, db.Insert(db.DefaultContext, tok))
			return user_model.NewAccessTokenBot(tok)
		}
		projectToken := newToken(auth_model.AccessTokenOwnerProject, 3, project.ID, "cs657-project")
		assert.Equal(t, []int64{3}, search(t, projectToken, 0, code_indexer.SearchModeExact, leakMarker))
		assert.Equal(t, []int64{3}, search(t, projectToken, 3, code_indexer.SearchModeExact, leakMarker))
		assert.Empty(t, search(t, projectToken, 2, code_indexer.SearchModeExact, leakMarker))
		assert.Equal(t, []int64{2}, search(t, newToken(auth_model.AccessTokenOwnerRepo, 2, 0, "cs657-repo"), 0, code_indexer.SearchModeExact, leakMarker))
		assert.Equal(t, []int64{3, 5}, search(t, newToken(auth_model.AccessTokenOwnerOrg, 3, 0, "cs657-org"), 0, code_indexer.SearchModeExact, leakMarker))
		assert.Empty(t, search(t, user_model.NewActionsUser(), 0, code_indexer.SearchModeExact, leakMarker))
	})

	// a permission lost while the readable set is cached hides the repository from the results and the counts
	t.Run("revoked while cached", func(t *testing.T) {
		member := user(15)
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		require.NoError(t, repo_module.AddCollaborator(ctx, repo(2), member, perm.AccessModeRead))
		codesearch.ReadableCache.Purge()
		assert.Equal(t, []int64{1, 2, 4, 5}, search(t, member, 0, code_indexer.SearchModeExact, leakMarker))

		require.NoError(t, repo_module.DeleteCollaboration(ctx, repo(2), member.ID))
		assert.Equal(t, []int64{1, 4, 5}, search(t, member, 0, code_indexer.SearchModeExact, leakMarker))
	})
}
