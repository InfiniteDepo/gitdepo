// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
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
		require.NoError(t, p.indexOnPod(t.Context(), "", id, false))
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

	// the leftover check lists every pod and deletes a pod's documents of another pod's repository on that pod,
	// so the list names each repository once, on its own pod, where a delete routed by ID reaches it
	all, err := p.IndexedRepoIDs(t.Context())
	require.NoError(t, err)
	slices.Sort(all)
	assert.Equal(t, []int64{1, 2}, all)
	assert.Equal(t, []int64{2}, podIDs(t, pods[0]), "the misplaced documents are gone")
	assert.Equal(t, []int64{1}, podIDs(t, pods[1]))
	require.NoError(t, p.Delete(t.Context(), 1))
	assert.Empty(t, podIDs(t, pods[1]))
	assert.Equal(t, []int64{2}, podIDs(t, pods[0]))
	assert.NoError(t, p.Ping(t.Context()))
}

// The purge removes the documents a pod holds of a repository that belongs to another pod.
func TestSearchPodsPurgeMisplaced(t *testing.T) {
	unittest.PrepareTestEnv(t)
	pods := newPods(t, 2)
	defer test.MockVariableValue(&indexerQueue, nil)()
	pushFiles(t, 1, "", map[string]string{"pods.txt": "podsmarker"})
	require.NoError(t, index(git.DefaultContext, pods[0], 1, true)) // on the wrong pod only
	require.NoError(t, index(git.DefaultContext, pods[1], 1, true))

	_, err := PurgeOrphans(t.Context())
	require.NoError(t, err)
	assert.Empty(t, podIDs(t, pods[0]), "repository 1 belongs to pod 1")
	assert.Equal(t, []int64{1}, podIDs(t, pods[1]), "a live repository stays on its own pod")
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

// Only a page that shows the counts asks the pods for them, and a pod's partial counts make the merged ones partial.
func TestSearchPodsPartialCounts(t *testing.T) {
	for _, c := range []struct{ facets, partial bool }{{false, false}, {true, false}, {true, true}} {
		var asked podSearchRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&asked)
			resp := podSearchResponse{Total: 1, Results: []*internal.SearchResult{{RepoID: 1, Filename: "x"}}}
			if asked.CountRepos {
				resp.Repos, resp.Partial = []*internal.SearchResultRepo{{RepoID: 1, Count: 1}}, c.partial
			}
			_ = json.NewEncoder(w).Encode(resp)
		}))
		defer srv.Close()
		defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, []string{srv.URL})()
		report := &SearchReport{CountFacets: c.facets}
		_, _, _, err := PerformSearch(t.Context(), &SearchOptions{
			RepoIDs: []int64{1}, Keyword: "x", Report: report, Paginator: &db.ListOptions{Page: 1, PageSize: 10},
		})
		require.NoError(t, err)
		assert.Equal(t, c.facets, asked.CountRepos)
		assert.Equal(t, 10, asked.Take, "the pod builds the files up to the page")
		assert.Equal(t, c.partial, report.Partial)
		assert.Equal(t, c.facets, len(report.Repos) == 1)
	}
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

// Only a pod's own busy answer is busy: any other 503 (a proxy, a pod starting up) is an error.
func TestSearchPodsOtherUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, []string{srv.URL})()
	_, _, _, err := PerformSearch(t.Context(), &SearchOptions{
		RepoIDs: []int64{1}, Keyword: "x", Paginator: &db.ListOptions{Page: 1, PageSize: 10},
	})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrSearchBusy)
}

// Ping asks the pods at once, gives up on a hung one after podPingTimeout and keeps its answer for a while.
func TestSearchPodsPing(t *testing.T) {
	defer test.MockVariableValue(&podPingTimeout, 200*time.Millisecond)()
	var calls atomic.Int32
	release := make(chan struct{})
	hang := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	hung, hung2 := httptest.NewServer(hang), httptest.NewServer(hang)
	defer hung.Close()
	defer hung2.Close()
	defer close(release) // before the servers close, which wait for their handlers
	ok := httptest.NewServer(PodHandler(internal.NewDummyIndexer()))
	defer ok.Close()
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, []string{hung.URL, ok.URL, hung2.URL})()
	p := currentIndexer().(*searchPods)

	start := time.Now()
	require.Error(t, p.Ping(t.Context()))
	assert.Less(t, time.Since(start), 2*time.Second, "the hung pods are asked at once, not one after the other")
	assert.EqualValues(t, 2, calls.Load())
	require.Error(t, p.Ping(t.Context()))
	assert.EqualValues(t, 2, calls.Load(), "the answer is kept")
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
	host := strings.TrimPrefix(srv.URL, "http://")
	sign := func(unix int64, urlPath string) string {
		return strconv.FormatInt(unix, 10) + ":" + podSignature(host, urlPath, unix, body)
	}
	assert.Equal(t, http.StatusOK, post(sign(now, "/api/code_search/list"), body))
	assert.Equal(t, http.StatusUnauthorized, post(strconv.FormatInt(now, 10)+":"+podSignature("other-pod:3000", "/api/code_search/list", now, body), body), "signed for another pod")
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
	assert.Equal(t, []*internal.SearchResult{r(1, 2), r(1, 1)}, results, "by score, a tie by repository, then paged")
	assert.Equal(t, []*internal.SearchResultLanguages{{Language: "C", Count: 4}, {Language: "Go", Count: 2}}, langs)

	// ties are broken by repository, file and position whichever pod answered first
	f := func(repo int64, file string, start int) *internal.SearchResult {
		return &internal.SearchResult{RepoID: repo, Filename: file, StartIndex: start, Score: 1}
	}
	want := []*internal.SearchResult{f(1, "a", 0), f(1, "a", 5), f(1, "b", 0), f(2, "a", 0)}
	for _, answers := range [][]podSearchResponse{
		{{Results: []*internal.SearchResult{f(2, "a", 0)}}, {Results: []*internal.SearchResult{f(1, "b", 0), f(1, "a", 5), f(1, "a", 0)}}},
		{{Results: []*internal.SearchResult{f(1, "a", 5), f(1, "b", 0), f(1, "a", 0)}}, {Results: []*internal.SearchResult{f(2, "a", 0)}}},
	} {
		_, results, _, _ = mergePodAnswers(answers, 0, 10)
		assert.Equal(t, want, results)
	}

	_, results, _, _ = mergePodAnswers([]podSearchResponse{{Results: []*internal.SearchResult{r(1, 1)}}}, 5, 10)
	assert.Empty(t, results, "past the end")
}

type modeIndexer struct {
	internal.Indexer
	symbols bool
}

func (m modeIndexer) SupportsSymbols() bool { return m.symbols }

func (modeIndexer) Search(context.Context, *internal.SearchOptions) (int64, []*internal.SearchResult, []*internal.SearchResultLanguages, error) {
	return 0, nil, nil, nil
}

// A pod refuses a mode it doesn't know, and the symbol mode unless its own indexer searches symbols: it would
// otherwise answer a text search, uses taken for definitions.
func TestPodSearchModes(t *testing.T) {
	search := func(idx internal.Indexer, mode internal.CodeSearchMode) error {
		_, err := podSearch(t.Context(), idx, &podSearchRequest{RepoIDs: []int64{1}, Keyword: "Store", Mode: mode, Take: 10})
		return err
	}
	plain := internal.NewDummyIndexer()
	for _, idx := range []internal.Indexer{modeIndexer{Indexer: plain}, modeIndexer{Indexer: plain, symbols: true}} {
		for _, mode := range []internal.CodeSearchMode{internal.CodeSearchModeExact, internal.CodeSearchModeUnion, internal.CodeSearchModeFuzzy, internal.CodeSearchModeRegex} {
			require.NoError(t, search(idx, mode), mode)
		}
		require.ErrorIs(t, search(idx, internal.CodeSearchModeSymbol+1), internal.ErrInvalidQuery)
		require.ErrorIs(t, search(idx, -1), internal.ErrInvalidQuery)
	}
	require.ErrorIs(t, search(plain, internal.CodeSearchModeSymbol), ErrSymbolsNotSupported)
	require.ErrorIs(t, search(modeIndexer{Indexer: plain}, internal.CodeSearchModeSymbol), ErrSymbolsNotSupported)
	require.NoError(t, search(modeIndexer{Indexer: plain, symbols: true}, internal.CodeSearchModeSymbol))
}
