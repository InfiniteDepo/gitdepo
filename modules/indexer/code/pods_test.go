// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"forgejo.org/models/db"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/indexer/code/bleve"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newPods starts n search pods with a bleve index each and points the instance at them.
func newPods(t *testing.T, n int) []internal.Indexer {
	t.Helper()
	var urls []string
	var idxs []internal.Indexer
	for range n {
		idx := bleve.NewIndexer(t.TempDir())
		_, err := idx.Init(t.Context())
		require.NoError(t, err)
		t.Cleanup(idx.Close)
		srv := httptest.NewServer(PodHandler(idx))
		t.Cleanup(srv.Close)
		urls = append(urls, srv.URL)
		idxs = append(idxs, idx)
	}
	t.Cleanup(test.MockVariableValue(&setting.Indexer.RepoSearchPods, urls))
	return idxs
}

func podIDs(t *testing.T, idx internal.Indexer) []int64 {
	t.Helper()
	ids, err := idx.(internal.RepoLister).IndexedRepoIDs(t.Context())
	require.NoError(t, err)
	slices.Sort(ids)
	return ids
}

// Each repository is indexed on its own pod, a search asks each pod about its own of the readable repositories
// only, and a pod's documents of a repository it isn't asked about never show nor count.
func TestSearchPodsRouting(t *testing.T) {
	unittest.PrepareTestEnv(t)
	pods := newPods(t, 2)
	p, ok := currentIndexer().(*searchPods)
	require.True(t, ok)

	for _, id := range []int64{1, 2} {
		pushFiles(t, id, "", map[string]string{"pods.txt": "podsmarker " + strconv.FormatInt(id, 10)})
		require.NoError(t, p.indexOnPod(t.Context(), id, false))
	}
	assert.Equal(t, []int64{2}, podIDs(t, pods[0]), "2 %% 2 = 0")
	assert.Equal(t, []int64{1}, podIDs(t, pods[1]))

	// pod 0 also holds documents of repository 1, which it is never asked about
	require.NoError(t, index(git.DefaultContext, pods[0], 1, true))
	assert.Equal(t, []int64{1, 2}, podIDs(t, pods[0]))

	search := func(ids ...int64) ([]int64, int, int) {
		t.Helper()
		total, results, langs, err := PerformSearch(t.Context(), &SearchOptions{
			RepoIDs: ids, Keyword: "podsmarker", Mode: SearchModeExact, Paginator: &db.ListOptions{Page: 1, PageSize: 20},
		})
		require.NoError(t, err)
		langCount := 0
		for _, l := range langs {
			langCount += l.Count
		}
		got := results.RepoIDs()
		slices.Sort(got)
		return got, total, langCount
	}
	got, total, langs := search(2)
	assert.Equal(t, []int64{2}, got)
	assert.Equal(t, 1, total, "pod 0's documents of repository 1 count")
	assert.Equal(t, 1, langs)
	got, total, langs = search(1, 2)
	assert.Equal(t, []int64{1, 2}, got)
	assert.Equal(t, 2, total)
	assert.Equal(t, 2, langs)
	got, total, _ = search()
	assert.Empty(t, got, "no readable repository searches nothing")
	assert.Zero(t, total)

	// paging over the merged results
	total, results, _, err := PerformSearch(t.Context(), &SearchOptions{
		RepoIDs: []int64{1, 2}, Keyword: "podsmarker", Mode: SearchModeExact, Paginator: &db.ListOptions{Page: 2, PageSize: 1},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	assert.Len(t, results, 1)

	// the leftover check lists every pod, deletes go to the repository's pod
	all, err := p.IndexedRepoIDs(t.Context())
	require.NoError(t, err)
	slices.Sort(all)
	assert.Equal(t, []int64{1, 1, 2}, all)
	require.NoError(t, p.Delete(t.Context(), 1))
	assert.Empty(t, podIDs(t, pods[1]))
	assert.Equal(t, []int64{1, 2}, podIDs(t, pods[0]), "only the repository's own pod is asked to delete")
	assert.NoError(t, p.Ping(t.Context()))
}

// A pod that answers about a repository it wasn't asked about fails the whole search.
func TestSearchPodsForeignResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(podSearchResponse{Total: 1, Results: []*internal.SearchResult{{RepoID: 99, Filename: "x"}}})
	}))
	defer srv.Close()
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, []string{srv.URL})()
	_, results, _, err := PerformSearch(t.Context(), &SearchOptions{
		RepoIDs: []int64{1}, Keyword: "x", Paginator: &db.ListOptions{Page: 1, PageSize: 10},
	})
	require.ErrorIs(t, err, errPodForeignResult)
	assert.Empty(t, results)
}

// A pod with every search slot taken answers busy, and so does the search.
func TestSearchPodsBusy(t *testing.T) {
	defer test.MockVariableValue(&searchQueueWait, 20*time.Millisecond)()
	idx := &blockingIndexer{Indexer: internal.NewDummyIndexer(), started: make(chan struct{}, 1), release: make(chan struct{})}
	srv := httptest.NewServer(PodHandler(idx))
	defer srv.Close()
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, []string{srv.URL})()
	for range cap(searchSlots) {
		searchSlots <- struct{}{}
	}
	defer func() {
		for range cap(searchSlots) {
			<-searchSlots
		}
	}()
	_, _, _, err := PerformSearch(t.Context(), &SearchOptions{
		RepoIDs: []int64{1}, Keyword: "x", Paginator: &db.ListOptions{Page: 1, PageSize: 10},
	})
	require.ErrorIs(t, err, ErrSearchBusy)
}

func TestSearchPodsSignature(t *testing.T) {
	srv := httptest.NewServer(PodHandler(internal.NewDummyIndexer()))
	defer srv.Close()
	post := func(header string, body []byte) int {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/code_search/list", bytes.NewReader(body))
		require.NoError(t, err)
		if header != "" {
			req.Header.Set(podSignatureHeader, header)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}
	body := []byte("{}")
	now := time.Now().Unix()
	sign := func(unix int64, urlPath string) string {
		return strconv.FormatInt(unix, 10) + ":" + podSignature(urlPath, unix, body)
	}
	assert.Equal(t, http.StatusOK, post(sign(now, "/api/code_search/list"), body))
	assert.Equal(t, http.StatusUnauthorized, post("", body))
	assert.Equal(t, http.StatusUnauthorized, post(sign(now, "/api/code_search/search"), body), "signed for another action")
	assert.Equal(t, http.StatusUnauthorized, post(sign(now-120, "/api/code_search/list"), body), "too old")
	assert.Equal(t, http.StatusUnauthorized, post(sign(now, "/api/code_search/list"), []byte(`{"x":1}`)), "another body")
}

func TestMergePodAnswers(t *testing.T) {
	r := func(repo int64, score float64) *internal.SearchResult {
		return &internal.SearchResult{RepoID: repo, Score: score}
	}
	total, results, langs, err := mergePodAnswers([]podSearchResponse{
		{Total: 5, Results: []*internal.SearchResult{r(2, 3), r(2, 1)}, Languages: []*internal.SearchResultLanguages{{Language: "Go", Count: 2}, {Language: "C", Count: 1}}},
		{Total: 3, Results: []*internal.SearchResult{r(1, 2), r(1, 1)}, Languages: []*internal.SearchResultLanguages{{Language: "C", Count: 3}}},
	}, 1, 2)
	require.NoError(t, err)
	assert.EqualValues(t, 8, total)
	assert.Equal(t, []*internal.SearchResult{r(1, 2), r(2, 1)}, results, "by score, a tie in pod order, then paged")
	assert.Equal(t, []*internal.SearchResultLanguages{{Language: "C", Count: 4}, {Language: "Go", Count: 2}}, langs)

	_, results, _, _ = mergePodAnswers([]podSearchResponse{{Results: []*internal.SearchResult{r(1, 1)}}}, 5, 10)
	assert.Empty(t, results, "past the end")
}
