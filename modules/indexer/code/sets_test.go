// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/indexer/code/bleve"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newSetPods starts n search pods with a bleve index each and returns their URLs and indexes.
func newSetPods(t *testing.T, n int) ([]string, []internal.Indexer) {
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
	return urls, idxs
}

// runIndexQueue runs the code indexer queue with handle; the returned flush waits for the items pushed so far.
func runIndexQueue(t *testing.T, name string, handle func(*internal.IndexerData) error) func() {
	t.Helper()
	q := queue.CreateUniqueQueue(t.Context(), name, func(items ...*internal.IndexerData) (unhandled []*internal.IndexerData) {
		for _, item := range items {
			if err := handle(item); err != nil {
				unhandled = append(unhandled, item)
			}
		}
		return unhandled
	})
	require.NotNil(t, q)
	t.Cleanup(test.MockVariableValue(&indexerQueue, q))
	go q.Run()
	t.Cleanup(func() { q.ShutdownWait(5 * time.Second) })
	return func() { require.NoError(t, q.FlushWithContext(t.Context(), 20*time.Second)) }
}

func useSets(t *testing.T, blue, green []string) {
	t.Helper()
	forgetSetStates()
	t.Cleanup(forgetSetStates)
	t.Cleanup(test.MockVariableValue(&setting.Indexer.RepoSearchPods, blue))
	t.Cleanup(test.MockVariableValue(&setting.Indexer.RepoSearchPodsGreen, green))
}

func setState(t *testing.T, name string) string {
	t.Helper()
	sets, err := IndexSets(t.Context())
	require.NoError(t, err)
	for _, s := range sets {
		if s.Name == name {
			return s.State
		}
	}
	return "missing"
}

// A rebuild fills the green set while search answers from the blue one, pushes go into both, search switches only
// once the rebuild is complete, and the blue set can then be emptied.
func TestIndexSetsRebuildAndSwitch(t *testing.T) {
	unittest.PrepareTestEnv(t)
	// only repository 1 is to index, so that a rebuild can complete
	_, err := db.GetEngine(t.Context()).Exec("UPDATE repository SET is_empty = ? WHERE id <> 1", true)
	require.NoError(t, err)
	const repoID = 1
	blueURLs, blue := newSetPods(t, 1)
	greenURLs, green := newSetPods(t, 1)
	useSets(t, blueURLs, greenURLs)
	flush := runIndexQueue(t, "code_indexer_sets_test", func(item *internal.IndexerData) error {
		return indexOnSets(t.Context(), item)
	})
	found := func(idx internal.Indexer, keyword string) bool {
		return len(searchFiles(t, idx, repoID, keyword)) > 0
	}
	searched := func(keyword string) bool {
		t.Helper()
		_, results, _, err := PerformSearch(t.Context(), &SearchOptions{
			RepoIDs: []int64{repoID}, Keyword: keyword, Mode: SearchModeExact, Paginator: &db.ListOptions{Page: 1, PageSize: 20},
		})
		require.NoError(t, err)
		return len(results) > 0
	}
	repo, err := repo_model.GetRepositoryByID(t.Context(), repoID)
	require.NoError(t, err)

	pushFiles(t, repoID, "", map[string]string{"sets.txt": "bluemarker"})
	UpdateRepoIndexer(repo)
	flush()
	assert.True(t, found(blue[0], "bluemarker"))
	assert.False(t, found(green[0], "bluemarker"), "an empty set isn't indexed into")
	assert.Equal(t, repo_model.CodeIndexSetActive, setState(t, SetBlue))
	assert.Equal(t, repo_model.CodeIndexSetIdle, setState(t, SetGreen))

	require.ErrorIs(t, SwitchSet(t.Context(), SetGreen), ErrIndexSetNotReady, "nothing rebuilt yet")
	require.ErrorIs(t, StartRebuild(t.Context(), SetBlue), ErrIndexSetNotReady, "the active set")
	require.ErrorIs(t, StartRebuild(t.Context(), "purple"), ErrUnknownIndexSet)

	require.NoError(t, StartRebuild(t.Context(), SetGreen))
	require.Eventually(t, func() bool { return setState(t, SetGreen) == repo_model.CodeIndexSetRebuilding }, 10*time.Second, 20*time.Millisecond)
	flush()
	assert.True(t, found(green[0], "bluemarker"), "rebuilt")
	sets, err := IndexSets(t.Context())
	require.NoError(t, err)
	require.Len(t, sets, 2)
	assert.True(t, sets[1].Ready())
	assert.Zero(t, sets[1].Pending)

	// pushes during the rebuild go into both sets
	pushFiles(t, repoID, "", map[string]string{"dual.txt": "dualmarker"})
	UpdateRepoIndexer(repo)
	flush()
	assert.True(t, found(blue[0], "dualmarker"))
	assert.True(t, found(green[0], "dualmarker"))

	// something only the green set holds isn't searched before the switch
	pushFiles(t, repoID, "", map[string]string{"green.txt": "greenonlymarker"})
	require.NoError(t, configuredSets()[1].indexer().indexOnPod(t.Context(), SetGreen, repoID, false))
	require.True(t, found(green[0], "greenonlymarker"))
	assert.False(t, searched("greenonlymarker"), "search answers from the active set only")

	require.NoError(t, SwitchSet(t.Context(), SetGreen))
	assert.True(t, searched("greenonlymarker"))
	assert.Equal(t, repo_model.CodeIndexSetStandby, setState(t, SetBlue))
	assert.Equal(t, repo_model.CodeIndexSetActive, setState(t, SetGreen))
	ctx := ActiveSetContext(t.Context())
	assert.Equal(t, SetGreen, repo_model.CodeIndexSetOf(ctx))

	require.NoError(t, EmptySet(t.Context(), SetBlue))
	require.Eventually(t, func() bool { return setState(t, SetBlue) == repo_model.CodeIndexSetIdle }, 10*time.Second, 20*time.Millisecond)
	assert.Empty(t, podIDs(t, blue[0]))
	assert.Zero(t, unittest.GetCount(t, &repo_model.RepoIndexerStatus{}, "index_set = ''", "indexer_type = 0"))
	pushFiles(t, repoID, "", map[string]string{"after.txt": "aftermarker"})
	UpdateRepoIndexer(repo)
	flush()
	assert.False(t, found(blue[0], "aftermarker"), "an emptied set isn't indexed into")
	assert.True(t, found(green[0], "aftermarker"))
}

// With one set, the sets keep no state and search goes to its pods.
func TestIndexSetsOneSet(t *testing.T) {
	unittest.PrepareTestEnv(t)
	urls, _ := newSetPods(t, 1)
	useSets(t, urls, nil)
	sets, err := IndexSets(t.Context())
	require.NoError(t, err)
	assert.Nil(t, sets)
	idx, err := activeIndexer(t.Context())
	require.NoError(t, err)
	assert.Equal(t, urls, idx.(*searchPods).pods)
	require.ErrorIs(t, StartRebuild(t.Context(), SetBlue), ErrUnknownIndexSet)
	assert.Zero(t, unittest.GetCount(t, &repo_model.CodeIndexSet{}))
}

// A pod that starts empty has its repositories queued once per start, and a change of the pod list queues the
// repositories that now belong to another pod.
func TestIndexSetsRepopulate(t *testing.T) {
	unittest.PrepareTestEnv(t)
	var mu sync.Mutex
	var queued []int64
	flush := runIndexQueue(t, "code_indexer_repopulate_test", func(item *internal.IndexerData) error {
		mu.Lock()
		defer mu.Unlock()
		if !item.Reindex || item.Set != SetBlue {
			t.Errorf("unexpected item %+v", item)
		}
		queued = append(queued, item.RepoID)
		return nil
	})
	took := func() []int64 {
		flush()
		mu.Lock()
		defer mu.Unlock()
		ids := queued
		queued = nil
		slices.Sort(ids)
		return ids
	}
	var all []int64
	require.NoError(t, db.GetEngine(t.Context()).Table("repository").Where("is_empty = ? AND trashed_unix = 0", false).Cols("id").Find(&all))
	slices.Sort(all)
	matching := func(f func(id int64) bool) []int64 {
		var ids []int64
		for _, id := range all {
			if f(id) {
				ids = append(ids, id)
			}
		}
		return ids
	}

	urls, idxs := newSetPods(t, 2)
	// pod 0 is not empty when it starts
	require.NoError(t, index(git.DefaultContext, idxs[0], 2, false))
	full := httptest.NewServer(PodHandler(idxs[0]))
	defer full.Close()
	pods := []string{full.URL, urls[1]}
	useSets(t, pods, nil)

	require.NoError(t, checkPods(t.Context()))
	assert.Equal(t, matching(func(id int64) bool { return id%2 == 1 }), took(), "the repositories of the pod that started empty")
	require.NoError(t, checkPods(t.Context()))
	assert.Empty(t, took(), "once per start of the pod")

	// a third pod
	third, _ := newSetPods(t, 1)
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, append(slices.Clone(pods), third[0]))()
	require.NoError(t, checkPods(t.Context()))
	assert.Equal(t, matching(func(id int64) bool { return id%2 != id%3 || id%3 == 2 }), took(), "moved, or on the new empty pod")
	require.NoError(t, checkPods(t.Context()))
	assert.Empty(t, took())
}
