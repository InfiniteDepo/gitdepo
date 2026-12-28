// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"context"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/indexer/code/bleve"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/json"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"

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

func noRecord(context.Context) error { return nil }

func globallockTryWork(name string) (bool, context.Context, globallock.ReleaseFunc, error) {
	return globallock.TryLock(context.Background(), setWorkKey(indexSet{name: name}))
}

func useSets(t *testing.T, blue, green []string) {
	t.Helper()
	t.Cleanup(test.MockVariableValue(&clearDelay, 0))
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

// waitIdle waits until the set's background work (clear, rebuild queueing) is done.
func waitIdle(t *testing.T, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		sets, err := IndexSets(db.DefaultContext)
		if err != nil {
			return false
		}
		i := slices.IndexFunc(sets, func(s *IndexSetStatus) bool { return s.Name == name })
		return i >= 0 && !sets[i].Busy()
	}, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		ok, _, release, err := globallockTryWork(name)
		if ok {
			release()
		}
		return err == nil && ok
	}, 10*time.Second, 20*time.Millisecond, "the work lock is released")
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
		_, err := indexOnSets(t.Context(), item)
		return err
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

	require.ErrorIs(t, SwitchSet(t.Context(), SetGreen, noRecord), ErrIndexSetNotReady, "nothing rebuilt yet")
	require.ErrorIs(t, StartRebuild(t.Context(), SetBlue, noRecord), ErrIndexSetNotReady, "the active set")
	require.ErrorIs(t, StartRebuild(t.Context(), "purple", noRecord), ErrUnknownIndexSet)

	require.NoError(t, StartRebuild(t.Context(), SetGreen, noRecord))
	waitIdle(t, SetGreen)
	assert.Equal(t, repo_model.CodeIndexSetRebuilding, setState(t, SetGreen))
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

	require.NoError(t, SwitchSet(t.Context(), SetGreen, noRecord))
	assert.True(t, searched("greenonlymarker"))
	assert.Equal(t, repo_model.CodeIndexSetStandby, setState(t, SetBlue))
	assert.Equal(t, repo_model.CodeIndexSetActive, setState(t, SetGreen))
	ctx := ActiveSetContext(t.Context())
	assert.Equal(t, SetGreen, repo_model.CodeIndexSetOf(ctx))

	require.NoError(t, EmptySet(t.Context(), SetBlue, noRecord))
	waitIdle(t, SetBlue)
	assert.Equal(t, repo_model.CodeIndexSetIdle, setState(t, SetBlue))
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
	require.ErrorIs(t, StartRebuild(t.Context(), SetBlue, noRecord), ErrUnknownIndexSet)
	assert.Zero(t, unittest.GetCount(t, &repo_model.CodeIndexSet{}))
	assert.False(t, NoActiveSet(t.Context()))

	// the set configured is not the active one (the active one was removed from the configuration): search
	// fails rather than answer from an incomplete set
	require.NoError(t, db.Insert(t.Context(), &repo_model.CodeIndexSet{Name: "", State: repo_model.CodeIndexSetStandby}))
	forgetSetStates()
	_, err = activeIndexer(t.Context())
	require.ErrorIs(t, err, ErrNoActiveIndexSet)
	assert.True(t, NoActiveSet(t.Context()))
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

	now := time.Unix(1_800_000_000, 0)
	defer timeutil.MockUnset()
	minute := func(list []string) {
		t.Helper()
		now = now.Add(time.Minute)
		timeutil.MockSet(now)
		defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, list)()
		require.NoError(t, checkPods(t.Context()))
	}
	for range 5 {
		minute(pods) // the first list settles (nothing to move), then its empty pods are found
	}
	assert.Equal(t, matching(func(id int64) bool { return id%2 == 1 }), took(), "the repositories of the pod that started empty")
	minute(pods)
	assert.Empty(t, took(), "once per start of the pod")

	// a third pod, during a rolling upgrade: instances with the old and the new list take turns
	third, _ := newSetPods(t, 1)
	more := append(slices.Clone(pods), third[0])
	for range 10 {
		minute(pods)
		minute(more)
	}
	assert.Empty(t, took(), "nothing moves while two lists are in use")
	minute(more)
	assert.Empty(t, took(), "the old list was reported 2 minutes ago")
	minute(more)
	moved := took()
	assert.Equal(t, matching(func(id int64) bool { return id%2 != id%3 }), moved, "moved, once the new list settled")
	minute(more)
	assert.Equal(t, matching(func(id int64) bool { return id%3 == 2 }), took(), "then the new pod, which started empty")
	for range 5 {
		minute(more)
	}
	assert.Empty(t, took(), "a list is handled once")
}

// An action is refused while a set's clear or rebuild queueing runs, and only an action that happens is recorded.
func TestIndexSetsBusy(t *testing.T) {
	unittest.PrepareTestEnv(t)
	blueURLs, _ := newSetPods(t, 1)
	greenURLs, _ := newSetPods(t, 1)
	useSets(t, blueURLs, greenURLs)
	runIndexQueue(t, "code_indexer_busy_test", func(*internal.IndexerData) error { return nil })
	defer test.MockVariableValue(&clearDelay, 2*time.Second)()
	recorded := 0
	record := func(context.Context) error { recorded++; return nil }

	require.NoError(t, StartRebuild(t.Context(), SetGreen, record))
	assert.Equal(t, 1, recorded)
	require.ErrorIs(t, EmptySet(t.Context(), SetGreen, record), ErrIndexSetBusy)
	require.ErrorIs(t, StartRebuild(t.Context(), SetGreen, record), ErrIndexSetBusy)
	require.ErrorIs(t, SwitchSet(t.Context(), SetGreen, record), ErrIndexSetNotReady)
	assert.Equal(t, 1, recorded, "refused actions are not recorded")

	// a stuck "clearing" set (its work stopped) is refused too until the pod check resumes it
	waitIdle(t, SetGreen)
	_, err := db.GetEngine(t.Context()).Exec("UPDATE code_index_set SET state = ? WHERE name = ?", repo_model.CodeIndexSetClearing, SetGreen)
	require.NoError(t, err)
	require.ErrorIs(t, EmptySet(t.Context(), SetGreen, record), ErrIndexSetBusy)
	assert.Equal(t, 1, recorded)
}

// After a restart, the pod check resumes a clear and a rebuild's queueing where they stopped.
func TestIndexSetsResume(t *testing.T) {
	unittest.PrepareTestEnv(t)
	var mu sync.Mutex
	var queued []int64
	flush := runIndexQueue(t, "code_indexer_resume_test", func(item *internal.IndexerData) error {
		mu.Lock()
		defer mu.Unlock()
		if item.Set == SetGreen {
			queued = append(queued, item.RepoID)
		}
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
	blueURLs, _ := newSetPods(t, 1)
	greenURLs, green := newSetPods(t, 1)
	useSets(t, blueURLs, greenURLs)
	var all []int64
	require.NoError(t, db.GetEngine(t.Context()).Table("repository").Where("is_empty = ? AND trashed_unix = 0", false).Cols("id").OrderBy("id").Find(&all))

	// mid-clear: the green pod still holds a repository and the set's rows say "clearing, then rebuild"
	require.NoError(t, index(repo_model.WithCodeIndexSet(git.DefaultContext, SetGreen), green[0], 1, false))
	require.NotEmpty(t, podIDs(t, green[0]))
	require.NoError(t, db.Insert(t.Context(), &repo_model.CodeIndexSet{Name: SetGreen, State: repo_model.CodeIndexSetClearing, Rebuild: true}))
	forgetSetStates()
	require.NoError(t, checkPods(t.Context()))
	waitIdle(t, SetGreen)
	assert.Empty(t, podIDs(t, green[0]), "emptied")
	assert.Zero(t, unittest.GetCount(t, &repo_model.RepoIndexerStatus{}, "index_set = 'green'"))
	assert.Equal(t, all, took(), "and every repository queued")

	// mid-queueing: the rebuild had queued up to the third repository
	_, err := db.GetEngine(t.Context()).Exec("UPDATE code_index_set SET queued_through = ? WHERE name = ?", all[2], SetGreen)
	require.NoError(t, err)
	require.NoError(t, checkPods(t.Context()))
	waitIdle(t, SetGreen)
	assert.Equal(t, all[3:], took(), "the rest only")
	row, err := repo_model.GetCodeIndexSet(t.Context(), SetGreen)
	require.NoError(t, err)
	assert.EqualValues(t, -1, row.QueuedThrough)
	require.NoError(t, checkPods(t.Context()))
	assert.Empty(t, took(), "nothing left to resume")
}

// A queue item that fails in one set is retried in that set only.
func TestIndexSetsRetryOneSet(t *testing.T) {
	unittest.PrepareTestEnv(t)
	blueURLs, blue := newSetPods(t, 1)
	down := httptest.NewServer(nil)
	down.Close()
	useSets(t, blueURLs, []string{down.URL})
	require.NoError(t, db.Insert(t.Context(), &repo_model.CodeIndexSet{Name: SetGreen, State: repo_model.CodeIndexSetStandby}))
	forgetSetStates()

	retry, err := indexOnSets(t.Context(), &internal.IndexerData{RepoID: 1})
	require.Error(t, err)
	require.NotNil(t, retry)
	assert.Equal(t, SetGreen, retry.Set, "only the set that failed")
	assert.Equal(t, []int64{1}, podIDs(t, blue[0]), "indexed in the set that answered")

	retry, err = indexOnSets(t.Context(), &internal.IndexerData{RepoID: 1, Set: SetGreen})
	require.Error(t, err)
	assert.Equal(t, SetGreen, retry.Set)
	retry, err = indexOnSets(t.Context(), &internal.IndexerData{RepoID: 1, Set: SetBlue})
	require.NoError(t, err)
	assert.Nil(t, retry)
}

// An instance whose pod check fails (a pod is down, e.g. while the search pods roll) still reports its pod list, so
// another list doesn't look settled while this one is in use.
func TestIndexSetsReportWhenPodDown(t *testing.T) {
	unittest.PrepareTestEnv(t)
	runIndexQueue(t, "code_indexer_report_test", func(*internal.IndexerData) error { return nil })
	up, _ := newSetPods(t, 1)
	down := httptest.NewServer(nil)
	down.Close()
	old := []string{up[0], down.URL}
	useSets(t, old, nil)
	now := time.Unix(1_800_000_000, 0)
	defer timeutil.MockUnset()
	minute := func(list []string) error {
		now = now.Add(time.Minute)
		timeutil.MockSet(now)
		defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, list)()
		return checkPods(t.Context())
	}
	stored := func() []string {
		row, err := repo_model.GetCodeIndexSet(t.Context(), "")
		require.NoError(t, err)
		var pods []string
		require.NoError(t, json.Unmarshal([]byte(row.Pods), &pods))
		return pods
	}
	for range 4 {
		_ = minute(old) // settles (no pod is asked while the list settles), then the pod check fails
	}
	require.Equal(t, old, stored())
	require.Error(t, minute(old), "a pod is down")

	newer := []string{up[0]}
	for range 10 {
		require.Error(t, minute(old))
		require.NoError(t, minute(newer))
		assert.Equal(t, old, stored(), "the old list is still reported, so the new one isn't settled")
	}
}

// The set states are cached for the sets they were read for: states read for another configuration (here none, as
// any request without search pods reads them) are never taken for this one's.
func TestIndexSetStatesFollowConfiguration(t *testing.T) {
	unittest.PrepareTestEnv(t)
	forgetSetStates()
	t.Cleanup(forgetSetStates)
	_ = ActiveSetContext(t.Context())
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, []string{"http://search-0:3000"})()
	s, err := activeSet(t.Context())
	require.NoError(t, err)
	assert.Empty(t, s.key, "blue, active by default")
}
