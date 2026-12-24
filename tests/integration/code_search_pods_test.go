// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/indexer/code/bleve"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/routers"
	"forgejo.org/services/codesearch"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With the index on two search pods, each repository is indexed on its own pod through the queue, and a search
// shows and counts only the repositories the searcher may read, as with one index: hidden equals missing. The
// leftover check lists both pods.
func TestCodeSearchPods(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	codesearch.ReadableCache.Purge()
	t.Cleanup(codesearch.ReadableCache.Purge)

	var pods []string
	for range 2 {
		idx := bleve.NewIndexer(t.TempDir())
		_, err := idx.Init(t.Context())
		require.NoError(t, err)
		t.Cleanup(idx.Close)
		srv := httptest.NewServer(code_indexer.PodHandler(idx))
		t.Cleanup(srv.Close)
		pods = append(pods, srv.URL)
	}
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, pods)()

	// repo1: user2, public (pod 1). repo2: user2, private (pod 0). repo4: user5, public, user29 (restricted) is a
	// collaborator (pod 0). repo5: org3, made public here (pod 1).
	_, err := db.Exec(db.DefaultContext, "UPDATE repository SET is_private = ? WHERE id = 5", false)
	require.NoError(t, err)
	for _, id := range []int64{1, 2, 4, 5} {
		addLeakMarker(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: id}))
	}

	search := func(t *testing.T, doerID int64) []int64 {
		t.Helper()
		var doer *user_model.User
		if doerID != 0 {
			doer = unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: doerID})
		}
		total, results, langs, repos, err := codesearch.Search(t.Context(), doer, 0, nil, &code_indexer.SearchOptions{
			Keyword: leakMarker, Mode: code_indexer.SearchModeExact, Paginator: &db.ListOptions{Page: 1, PageSize: 50},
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
	for _, c := range []struct {
		name string
		doer int64
		want []int64
	}{
		{"anonymous", 0, []int64{1, 4, 5}},
		{"restricted", 29, []int64{4}},
		{"owner", 2, []int64{1, 2, 4, 5}},
		{"site admin", 1, []int64{1, 2, 4, 5}},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, search(t, c.doer))
		})
	}

	// repository 4 goes to the trash and its ledger row is lost: the pods' lists still name it
	_, err = db.Exec(db.DefaultContext, "UPDATE repository SET trashed_unix = 1 WHERE id = 4")
	require.NoError(t, err)
	require.NoError(t, repo_model.DeleteCodeIndexerRows(db.DefaultContext, 4))
	leftovers, err := code_indexer.IndexLeftovers(db.DefaultContext)
	require.NoError(t, err)
	assert.Equal(t, []int64{4}, leftovers)
	_, err = code_indexer.PurgeOrphans(db.DefaultContext)
	require.NoError(t, err)
	leftovers, err = code_indexer.IndexLeftovers(db.DefaultContext)
	require.NoError(t, err)
	assert.Empty(t, leftovers, "dropped from its pod by the queue item")
}

// The pod route exists only on a search pod, and there it refuses an unsigned request.
func TestCodeSearchPodRoute(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()

	req := NewRequestWithBody(t, "POST", "/api/code_search/list", strings.NewReader("{}"))
	MakeRequest(t, req, http.StatusNotFound)

	defer test.MockVariableValue(&setting.Indexer.RepoSearchPod, true)()
	defer test.MockVariableValue(&testWebRoutes, routers.NormalRoutes())()
	req = NewRequestWithBody(t, "POST", "/api/code_search/list", strings.NewReader("{}"))
	MakeRequest(t, req, http.StatusUnauthorized)
	req = NewRequestWithBody(t, "POST", "/api/code_search/list", strings.NewReader("{}"))
	req.Header.Set("X-Gitdepo-Search-Pod", strconv.FormatInt(time.Now().Unix(), 10)+":00")
	MakeRequest(t, req, http.StatusUnauthorized)
}
