// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/indexer/code/bleve"
	"forgejo.org/modules/queue"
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
	// the pods read the repositories through the main instance's content API, never from a mount
	content := httptest.NewServer(code_indexer.ContentHandler())
	t.Cleanup(content.Close)
	defer test.MockVariableValue(&setting.Indexer.RepoContentURL, content.URL)()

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

// The content API is never on the web router, search pods or not: the instances serve it on their own content
// port (cmd/web.go), and there only signed requests.
func TestCodeSearchContentRoute(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	body := `{"RepoID":1,"Commit":"65f1bf27bc3bf70f64657658635e66094edbcb4d"}`

	MakeRequest(t, NewRequestWithBody(t, "POST", "/api/code_search/content/tree", strings.NewReader(body)), http.StatusNotFound)
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, []string{"http://search-0:3000"})()
	defer test.MockVariableValue(&testWebRoutes, routers.NormalRoutes())()
	MakeRequest(t, NewRequestWithBody(t, "POST", "/api/code_search/content/tree", strings.NewReader(body)), http.StatusNotFound)

	content := httptest.NewServer(code_indexer.ContentHandler())
	defer content.Close()
	post := func(signature string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, content.URL+"/api/code_search/content/tree", strings.NewReader(body))
		require.NoError(t, err)
		if signature != "" {
			req.Header.Set("X-Gitdepo-Search-Pod", signature)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusUnauthorized, post(""), "unsigned")
	assert.Equal(t, http.StatusUnauthorized, post(strconv.FormatInt(time.Now().Unix(), 10)+":00"), "a bad signature")
	assert.Equal(t, http.StatusUnauthorized, post(strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)+":00"), "a stale timestamp")
}

// With two index sets, an admin rebuilds the inactive one, switches to it once it is complete and empties the
// old one; a refused action records nothing.
func TestCodeSearchIndexSetsAdmin(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	twoCodeIndexSets(t)

	session := loginUser(t, "user1")
	state := func(set string) string {
		t.Helper()
		doc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/admin/monitor/code_search"), http.StatusOK).Body)
		return strings.TrimSpace(doc.Find(`#code-search-sets [data-set="` + set + `"] .set-state`).Text())
	}
	post := func(set, action string, status int) {
		t.Helper()
		session.MakeRequest(t, NewRequest(t, "POST", "/admin/monitor/code_search/sets/"+set+"/"+action), status)
	}
	assert.Contains(t, state("blue"), "Active")
	assert.Equal(t, "Empty", state("green"))

	since := auditMaxID(t)
	post("green", "switch", http.StatusSeeOther)
	assert.Contains(t, flashMessage(t, session), "can't do that now")
	post("blue", "empty", http.StatusSeeOther)
	assert.Contains(t, flashMessage(t, session), "can't do that now")
	post("purple", "rebuild", http.StatusNotFound)
	post("green", "paint", http.StatusNotFound)
	assert.Empty(t, auditActions(t, since, "admin.code_search.set_switched"), "a refused switch is not recorded")
	assert.Empty(t, auditActions(t, since, "admin.code_search.set_emptied"))

	post("green", "rebuild", http.StatusSeeOther)
	assert.Equal(t, "green", adminOne(t, since, "admin.code_search.set_rebuild_started").TargetName)
	require.Eventually(t, func() bool {
		_ = queue.GetManager().FlushAll(db.DefaultContext, 10*time.Second)
		sets, err := code_indexer.IndexSets(db.DefaultContext)
		return err == nil && sets[1].Ready()
	}, 60*time.Second, 100*time.Millisecond)

	post("green", "switch", http.StatusSeeOther)
	assert.Equal(t, "green", adminOne(t, since, "admin.code_search.set_switched").TargetName)
	assert.Contains(t, state("green"), "Active")
	post("blue", "empty", http.StatusSeeOther)
	assert.Equal(t, "blue", adminOne(t, since, "admin.code_search.set_emptied").TargetName)
	require.Eventually(t, func() bool {
		sets, err := code_indexer.IndexSets(db.DefaultContext)
		return err == nil && sets[0].State == repo_model.CodeIndexSetIdle
	}, 30*time.Second, 100*time.Millisecond)

	// blue holds nothing now, so what is found comes from green
	total, results, _, _, err := codesearch.Search(t.Context(), nil, 0, nil, &code_indexer.SearchOptions{
		Keyword: "Description", Mode: code_indexer.SearchModeExact, Paginator: &db.ListOptions{Page: 1, PageSize: 10},
	})
	require.NoError(t, err)
	require.Positive(t, total, "found through green")
	assert.Equal(t, int64(1), results[0].RepoID)

	// several admins rebuild blue at once: one of them does
	since = auditMaxID(t)
	var start, done sync.WaitGroup
	start.Add(1)
	for range 8 {
		done.Go(func() {
			start.Wait()
			resp := session.MakeRequest(t, NewRequest(t, "POST", "/admin/monitor/code_search/sets/blue/rebuild"), NoExpectedStatus)
			assert.Equal(t, http.StatusSeeOther, resp.Code)
		})
	}
	start.Done()
	done.Wait()
	assert.Len(t, auditActions(t, since, "admin.code_search.set_rebuild_started"), 1, "exactly one rebuild")
	require.Eventually(t, func() bool {
		_ = queue.GetManager().FlushAll(db.DefaultContext, 10*time.Second)
		sets, err := code_indexer.IndexSets(db.DefaultContext)
		return err == nil && sets[0].Ready()
	}, 60*time.Second, 100*time.Millisecond)

	user2 := loginUser(t, "user2")
	user2.MakeRequest(t, NewRequest(t, "POST", "/admin/monitor/code_search/sets/blue/rebuild"), http.StatusForbidden)
}

// twoCodeIndexSets turns code search on with a blue and a green set of one bleve search pod each, and leaves only
// repositories 1 and 2 with git data to index.
func twoCodeIndexSets(t *testing.T) {
	t.Helper()
	t.Cleanup(test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true))
	codesearch.ReadableCache.Purge()
	t.Cleanup(codesearch.ReadableCache.Purge)

	pod := func() string {
		idx := bleve.NewIndexer(t.TempDir())
		_, err := idx.Init(t.Context())
		require.NoError(t, err)
		t.Cleanup(idx.Close)
		srv := httptest.NewServer(code_indexer.PodHandler(idx))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	content := httptest.NewServer(code_indexer.ContentHandler())
	t.Cleanup(content.Close)
	t.Cleanup(test.MockVariableValue(&setting.Indexer.RepoSearchPods, []string{pod()}))
	t.Cleanup(test.MockVariableValue(&setting.Indexer.RepoSearchPodsGreen, []string{pod()}))
	t.Cleanup(test.MockVariableValue(&setting.Indexer.RepoContentURL, content.URL))

	// most fixture repositories have no git data, which would keep the rebuild pending: index two of them
	_, err := db.Exec(db.DefaultContext, "UPDATE repository SET is_empty = ? WHERE id NOT IN (1, 2)", true)
	require.NoError(t, err)
}
