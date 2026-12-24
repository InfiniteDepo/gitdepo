// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/services/codesearch"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/tests"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// engineHits searches the index itself for keyword in repo id: what any search path, an admin's included, could
// find before the permission filter.
func engineHits(t *testing.T, id int64, keyword string) int {
	t.Helper()
	total, _, _, err := code_indexer.PerformSearch(t.Context(), &code_indexer.SearchOptions{
		RepoIDs:   []int64{id},
		Keyword:   keyword,
		Mode:      code_indexer.SearchModeExact,
		Paginator: &db.ListOptions{Page: 1, PageSize: 10},
	})
	require.NoError(t, err)
	return total
}

func codeIndexStatus(t *testing.T, token string) *api.CodeSearchIndexStatus {
	t.Helper()
	resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/admin/code_search").AddTokenAuth(token), http.StatusOK)
	status := &api.CodeSearchIndexStatus{}
	DecodeJSON(t, resp, status)
	return status
}

func codeSearchQueued(t *testing.T, resp *httptest.ResponseRecorder) int {
	t.Helper()
	queued := &api.CodeSearchQueued{}
	DecodeJSON(t, resp, queued)
	return queued.Queued
}

func codeSearchRepo(t *testing.T, owner *user_model.User, marker string, private bool) *repo_model.Repository {
	t.Helper()
	repo := forgery.CreateRepository(t, owner, &forgery.CreateRepositoryOptions{
		IsPrivate: private,
		Files:     forgery.MapFS{"marker.txt": forgery.MapFile(marker + " content\n")},
	})
	code_indexer.UpdateRepoIndexer(repo)
	require.Equal(t, 1, engineHits(t, repo.ID, marker))
	return repo
}

// A trashed repository leaves the index, comes back on restore, and leaves it for good when purged.
func TestCodeSearchTrashedAndDeleted(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		adminToken := getUserToken(t, "user1", auth_model.AccessTokenScopeAll)
		repo := codeSearchRepo(t, user2, "trashpurgemarker", false)

		user2Token := getUserToken(t, "user2", auth_model.AccessTokenScopeAll)
		restoreTrash := test.MockVariableValue(&setting.Trash.RetentionDays, 30)
		MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/repos/"+repo.FullName()).AddTokenAuth(user2Token), http.StatusNoContent)
		require.True(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID}).IsTrashed())
		assert.Zero(t, engineHits(t, repo.ID, "trashpurgemarker"), "trashed")
		assert.Zero(t, codeIndexStatus(t, adminToken).Orphans)
		resp := loginUser(t, "user1").MakeRequest(t, NewRequest(t, "GET", "/explore/code?q=trashpurgemarker"), http.StatusOK)
		assert.Zero(t, NewHTMLParser(t, resp.Body).Find(".repo-search-result").Length(), "an admin's search")

		MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("/api/v1/admin/trash/repo/%d/restore", repo.ID)).AddTokenAuth(adminToken), http.StatusNoContent)
		assert.Equal(t, 1, engineHits(t, repo.ID, "trashpurgemarker"), "restored")

		MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/repos/"+repo.FullName()).AddTokenAuth(user2Token), http.StatusNoContent)
		MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/admin/trash/repo/%d", repo.ID)).AddTokenAuth(adminToken), http.StatusNoContent)
		unittest.AssertNotExistsBean(t, &repo_model.Repository{ID: repo.ID})
		assert.Zero(t, engineHits(t, repo.ID, "trashpurgemarker"), "deleted")
		unittest.AssertNotExistsBean(t, &repo_model.RepoIndexerStatus{RepoID: repo.ID})

		// deleted for good without the trash
		restoreTrash()
		repo = codeSearchRepo(t, user2, "directdeletemarker", false)
		MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/repos/"+repo.FullName()).AddTokenAuth(user2Token), http.StatusNoContent)
		assert.Zero(t, engineHits(t, repo.ID, "directdeletemarker"), "deleted without the trash")
		assert.Zero(t, codeIndexStatus(t, adminToken).Orphans)
	})
}

// A transferred repository's code is found by who can read it at its new place, and no longer by the old owner.
func TestCodeSearchTransferred(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		repo := codeSearchRepo(t, user2, "transfermarker", true)

		found := func(user string) bool {
			resp := loginUser(t, user).MakeRequest(t, NewRequest(t, "GET", "/explore/code?q=transfermarker"), http.StatusOK)
			return NewHTMLParser(t, resp.Body).Find(".repo-search-result").Length() > 0
		}
		assert.True(t, found("user2"))
		assert.False(t, found("user5"))

		adminToken := getUserToken(t, "user1", auth_model.AccessTokenScopeAll)
		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/"+repo.FullName()+"/transfer", &api.TransferRepoOption{NewOwner: "user5"}).
			AddTokenAuth(adminToken), http.StatusAccepted)
		moved := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
		require.Equal(t, "user5", moved.OwnerName)
		t.Cleanup(func() {
			_ = repo_service.DeleteRepository(db.DefaultContext, user2, moved, false)
		})
		codesearch.ReadableCache.Purge() // user5's set from before the transfer may be reused for its TTL
		t.Cleanup(codesearch.ReadableCache.Purge)

		assert.False(t, found("user2"), "out of reach")
		assert.True(t, found("user5"))
		assert.Equal(t, 1, engineHits(t, repo.ID, "transfermarker"), "the entries stay with the repository")
	})
}

// The admin API reindexes one repository or all, purges what a missed purge left behind, shows the progress and
// records every action.
// purgeCodeIndexLeftovers drops what earlier tests left in the index, which outlives the fixtures: a repository they
// deleted, or a fixture reload, leaves documents without a repository, which the purge and the reindex count.
func purgeCodeIndexLeftovers(t *testing.T) {
	t.Helper()
	_, err := code_indexer.PurgeOrphans(db.DefaultContext)
	require.NoError(t, err)
	require.NoError(t, queue.GetManager().FlushAll(t.Context(), 30*time.Second))
	left, err := code_indexer.IndexLeftovers(db.DefaultContext)
	require.NoError(t, err)
	require.Empty(t, left)
}

func TestCodeSearchAdminAPI(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
		purgeCodeIndexLeftovers(t)
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		adminToken := getUserToken(t, "user1", auth_model.AccessTokenScopeAll)
		repo := codeSearchRepo(t, user2, "reindexmarker", false)

		t.Run("Refused", func(t *testing.T) {
			token := getUserToken(t, "user2", auth_model.AccessTokenScopeAll)
			MakeRequest(t, NewRequest(t, "GET", "/api/v1/admin/code_search").AddTokenAuth(token), http.StatusForbidden)
			MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/code_search/reindex").AddTokenAuth(token), http.StatusForbidden)
			MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/code_search/purge").AddTokenAuth(token), http.StatusForbidden)
			readToken := getUserToken(t, "user1", auth_model.AccessTokenScopeReadAdmin)
			MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/code_search/purge").AddTokenAuth(readToken), http.StatusForbidden)
			MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/code_search/reindex?repo=user2/nosuchrepo").AddTokenAuth(adminToken), http.StatusNotFound)

			defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, false)()
			MakeRequest(t, NewRequest(t, "GET", "/api/v1/admin/code_search").AddTokenAuth(adminToken), http.StatusNotFound)
			MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/code_search/reindex").AddTokenAuth(adminToken), http.StatusNotFound)
		})

		t.Run("Status", func(t *testing.T) {
			status := codeIndexStatus(t, adminToken)
			assert.Equal(t, setting.Indexer.RepoType, status.Type)
			assert.True(t, status.Available)
			assert.Positive(t, status.Repositories)
			assert.Positive(t, status.Indexed)
			assert.GreaterOrEqual(t, status.Repositories, status.Indexed)
		})

		t.Run("ReindexOne", func(t *testing.T) {
			// documents an incremental update can't fix: a commit the index never saw, recorded as indexed
			func() {
				defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, false)()
				resp := MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/"+repo.FullName()+"/contents/new.txt", &api.CreateFileOptions{
					ContentBase64: base64.StdEncoding.EncodeToString([]byte("freshmarker\n")),
				}).AddTokenAuth(getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)), http.StatusCreated)
				file := &api.FileResponse{}
				DecodeJSON(t, resp, file)
				_, err := db.GetEngine(t.Context()).Exec("UPDATE repo_indexer_status SET commit_sha = ? WHERE repo_id = ? AND indexer_type = ?",
					file.Commit.SHA, repo.ID, repo_model.RepoIndexerTypeCode)
				require.NoError(t, err)
			}()
			code_indexer.UpdateRepoIndexer(repo)
			require.Zero(t, engineHits(t, repo.ID, "freshmarker"))

			since := auditMaxID(t)
			resp := MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/code_search/reindex?repo="+repo.FullName()).AddTokenAuth(adminToken), http.StatusAccepted)
			assert.Equal(t, 1, codeSearchQueued(t, resp))
			assert.Equal(t, 1, engineHits(t, repo.ID, "freshmarker"))
			assert.Equal(t, 1, engineHits(t, repo.ID, "reindexmarker"))
			e := adminOne(t, since, "admin.code_search.reindexed")
			assert.Equal(t, "repo", e.TargetType)
			assert.Equal(t, repo.ID, e.TargetID)
			assert.EqualValues(t, 1, e.ActorID)
		})

		t.Run("ReindexAll", func(t *testing.T) {
			since := auditMaxID(t)
			resp := MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/code_search/reindex").AddTokenAuth(adminToken), http.StatusAccepted)
			stats, err := repo_model.GetCodeIndexStats(t.Context())
			require.NoError(t, err)
			assert.EqualValues(t, stats.Repositories, codeSearchQueued(t, resp))
			assert.Equal(t, 1, engineHits(t, repo.ID, "freshmarker"))
			e := adminOne(t, since, "admin.code_search.reindexed")
			assert.Equal(t, "code_index", e.TargetType)
			assert.Equal(t, "all repositories", e.TargetName)
		})

		t.Run("PurgeOrphans", func(t *testing.T) {
			// a delete whose purge was never queued (the instance stopped right after it)
			gone := codeSearchRepo(t, user2, "orphanmarker", false)
			func() {
				defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, false)()
				require.NoError(t, repo_service.DeleteRepositoryPermanently(db.DefaultContext, user2, gone, false))
			}()
			require.Equal(t, 1, engineHits(t, gone.ID, "orphanmarker"), "left in the index")
			assert.EqualValues(t, 1, codeIndexStatus(t, adminToken).Orphans)

			since := auditMaxID(t)
			resp := MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/code_search/purge").AddTokenAuth(adminToken), http.StatusAccepted)
			assert.Equal(t, 1, codeSearchQueued(t, resp))
			assert.Zero(t, engineHits(t, gone.ID, "orphanmarker"))
			assert.Zero(t, codeIndexStatus(t, adminToken).Orphans)
			e := adminOne(t, since, "admin.code_search.orphans_purged")
			assert.Equal(t, map[string]any{"repositories": float64(1)}, auditData(t, e)["counts"])

			// nothing left: still recorded, nothing queued
			resp = MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/code_search/purge").AddTokenAuth(adminToken), http.StatusAccepted)
			assert.Zero(t, codeSearchQueued(t, resp))
		})
	})
}

// The admin page shows the state and runs the same actions.
func TestCodeSearchAdminPage(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	purgeCodeIndexLeftovers(t)
	session := loginUser(t, "user1")

	resp := session.MakeRequest(t, NewRequest(t, "GET", "/admin/monitor/code_search"), http.StatusOK)
	doc := NewHTMLParser(t, resp.Body)
	assert.Equal(t, 1, doc.Find("#code-search-status").Length())
	assert.Equal(t, "0", doc.Find("#code-search-orphans").Text())

	since := auditMaxID(t)
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/monitor/code_search/reindex", map[string]string{"repo": "user2/repo1"}), http.StatusSeeOther)
	assert.Contains(t, flashMessage(t, session), "1 repository was queued")
	assert.Equal(t, "user2/repo1", adminOne(t, since, "admin.code_search.reindexed").TargetName)

	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/monitor/code_search/reindex", map[string]string{"repo": "user2/nosuchrepo"}), http.StatusSeeOther)
	assert.Contains(t, flashMessage(t, session), "There is no such repository")

	session.MakeRequest(t, NewRequest(t, "POST", "/admin/monitor/code_search/purge"), http.StatusSeeOther)
	assert.Contains(t, flashMessage(t, session), "0 deleted repositories")
	adminOne(t, since, "admin.code_search.orphans_purged")

	user2 := loginUser(t, "user2")
	user2.MakeRequest(t, NewRequest(t, "GET", "/admin/monitor/code_search"), http.StatusForbidden)
	user2.MakeRequest(t, NewRequest(t, "POST", "/admin/monitor/code_search/purge"), http.StatusForbidden)
	user2.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/monitor/code_search/reindex", map[string]string{"all": "true"}), http.StatusForbidden)
}
