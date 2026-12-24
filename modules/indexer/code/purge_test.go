// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/indexer/code/bleve"
	"forgejo.org/modules/indexer/code/elasticsearch"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/indexer/code/zoekt"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingIndexer fails every write, and records the deletes it is asked for.
type failingIndexer struct {
	internal.Indexer
	deletes []int64
	fail    bool
}

func (f *failingIndexer) Index(context.Context, *repo_model.Repository, string, string, bool, *internal.RepoChanges) error {
	return errors.New("index failed")
}

func (f *failingIndexer) Delete(_ context.Context, repoID int64) error {
	if f.fail {
		return errors.New("delete failed")
	}
	f.deletes = append(f.deletes, repoID)
	return nil
}

func codeStatusRows(t *testing.T, repoID int64) int64 {
	t.Helper()
	n, err := db.GetEngine(t.Context()).Where("repo_id = ? AND indexer_type = ?", repoID, repo_model.RepoIndexerTypeCode).Count(new(repo_model.RepoIndexerStatus))
	require.NoError(t, err)
	return n
}

func orphans(t *testing.T) []int64 {
	t.Helper()
	ids, err := repo_model.FindCodeIndexOrphans(t.Context(), 0, 100)
	require.NoError(t, err)
	return ids
}

// The status row is written before any document: an index run that fails half-way still leaves the ledger entry
// that makes the repository an orphan once it is gone, and the purge of a gone repository keeps the entry until
// the indexer has dropped its documents.
func TestIndexLedger(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	const repoID = 1
	idx := &failingIndexer{Indexer: internal.NewDummyIndexer()}

	require.Error(t, index(git.DefaultContext, idx, repoID, false))
	assert.EqualValues(t, 1, codeStatusRows(t, repoID), "the ledger row comes before the first document")
	assert.Empty(t, orphans(t))

	_, err := db.GetEngine(t.Context()).Exec("UPDATE repository SET trashed_unix = 1 WHERE id = ?", repoID)
	require.NoError(t, err)
	assert.Equal(t, []int64{repoID}, orphans(t), "a trashed repository the index may hold")

	idx.fail = true
	require.Error(t, index(git.DefaultContext, idx, repoID, false))
	assert.EqualValues(t, 1, codeStatusRows(t, repoID), "kept while the documents can't be dropped")

	idx.fail = false
	require.NoError(t, index(git.DefaultContext, idx, repoID, false))
	assert.Equal(t, []int64{repoID}, idx.deletes)
	assert.Zero(t, codeStatusRows(t, repoID))
	assert.Empty(t, orphans(t))

	// a repository whose row is gone for good, with ledger rows left behind
	require.NoError(t, db.Insert(t.Context(), &repo_model.RepoIndexerStatus{RepoID: 999999, CommitSha: "x"}))
	require.NoError(t, repo_model.SetIndexerBranch(t.Context(), 999999, "b", "x"))
	assert.Equal(t, []int64{999999}, orphans(t))
	require.NoError(t, index(git.DefaultContext, idx, 999999, false))
	assert.Equal(t, []int64{repoID, 999999}, idx.deletes)
	assert.Empty(t, orphans(t))
	branches, err := repo_model.GetIndexerBranches(t.Context(), 999999)
	require.NoError(t, err)
	assert.Empty(t, branches)
}

// testPurge: on each indexer, a trashed repository's documents are no longer found once its queue item ran, a
// restore indexes it again, and a reindex drops and rebuilds it. zoekt loads and unloads shards asynchronously.
func testPurge(t *testing.T, indexer internal.Indexer) {
	const repoID = 1
	pushFiles(t, repoID, "", map[string]string{"purge.txt": "purgemarker content"})
	found := func(want int64) func() bool {
		return func() bool {
			total, _, _, err := indexer.Search(db.DefaultContext, &internal.SearchOptions{
				RepoIDs:   []int64{repoID},
				Keyword:   "purgemarker",
				Mode:      SearchModeExact,
				Paginator: &db.ListOptions{Page: 1, PageSize: 20},
			})
			return err == nil && total == want
		}
	}
	setTrashed := func(trashed int) {
		_, err := db.GetEngine(t.Context()).Exec("UPDATE repository SET trashed_unix = ? WHERE id = ?", trashed, repoID)
		require.NoError(t, err)
	}
	// trashed right after it was indexed: Elasticsearch has not refreshed the documents yet, and a purge must still
	// take them (the ledger row goes with it, so nothing could find them later)
	require.NoError(t, index(git.DefaultContext, indexer, repoID, false))
	setTrashed(1)
	require.NoError(t, index(git.DefaultContext, indexer, repoID, false))
	require.Eventually(t, found(0), 5*time.Second, 50*time.Millisecond, "trashed at once")
	require.Never(t, found(1), 2*time.Second, 100*time.Millisecond, "documents of the last bulk stayed")
	setTrashed(0)

	require.NoError(t, index(git.DefaultContext, indexer, repoID, false))
	require.Eventually(t, found(1), 5*time.Second, 50*time.Millisecond, "indexed")

	setTrashed(1)
	require.NoError(t, index(git.DefaultContext, indexer, repoID, false))
	assert.Eventually(t, found(0), 5*time.Second, 50*time.Millisecond, "trashed")
	assert.Zero(t, codeStatusRows(t, repoID))
	assert.Empty(t, orphans(t))

	setTrashed(0)
	require.NoError(t, index(git.DefaultContext, indexer, repoID, false))
	assert.Eventually(t, found(1), 5*time.Second, 50*time.Millisecond, "restored")

	require.NoError(t, index(git.DefaultContext, indexer, repoID, true))
	assert.Eventually(t, found(1), 5*time.Second, 50*time.Millisecond, "reindexed")
	assert.EqualValues(t, 1, codeStatusRows(t, repoID))

	setTrashed(1)
	assert.Equal(t, []int64{repoID}, orphans(t))
	require.NoError(t, index(git.DefaultContext, indexer, repoID, true), "a reindex of a trashed repository only drops it")
	assert.Eventually(t, found(0), 5*time.Second, 50*time.Millisecond, "dropped by the reindex")
	assert.Empty(t, orphans(t))
}

func TestBlevePurge(t *testing.T) {
	unittest.PrepareTestEnv(t)
	idx := bleve.NewIndexer(t.TempDir())
	_, err := idx.Init(t.Context())
	require.NoError(t, err)
	defer idx.Close()
	testPurge(t, idx)
}

func TestZoektPurge(t *testing.T) {
	unittest.PrepareTestEnv(t)
	idx := zoekt.NewIndexer(t.TempDir())
	if _, err := idx.Init(t.Context()); err != nil {
		t.Skipf("zoekt is not available: %v", err)
	}
	defer idx.Close()
	testPurge(t, idx)
}

func TestESPurge(t *testing.T) {
	unittest.PrepareTestEnv(t)
	u := os.Getenv("TEST_INDEXER_CODE_ES_URL")
	if u == "" {
		t.Skip("TEST_INDEXER_CODE_ES_URL is not set")
	}
	idx := elasticsearch.NewIndexer(u, "gitea_codes_purge")
	_, err := idx.Init(t.Context())
	require.NoError(t, err)
	defer idx.Close()
	testPurge(t, idx)
}

// testLeftovers: documents whose ledger row is lost are found by listing the index, once their repository is gone
// or trashed, and PurgeOrphans and ReindexAll queue them; the queue item then drops them.
func testLeftovers(t *testing.T, indexer internal.Indexer) {
	const repoID = 1
	ctx := t.Context()
	defer test.MockVariableValue(&indexerQueue, queue.CreateUniqueQueue[*internal.IndexerData](ctx, "code_indexer_leftovers_test", nil))()
	old := globalIndexer.Load()
	globalIndexer.Store(&indexer)
	defer globalIndexer.Store(old)
	listed := func(want bool) func() bool {
		return func() bool {
			ids, err := indexer.(internal.RepoLister).IndexedRepoIDs(db.DefaultContext)
			return err == nil && slices.Contains(ids, repoID) == want
		}
	}

	pushFiles(t, repoID, "", map[string]string{"leftover.txt": "leftovermarker"})
	require.NoError(t, index(git.DefaultContext, indexer, repoID, false))
	require.Eventually(t, listed(true), 5*time.Second, 50*time.Millisecond)
	leftovers, err := IndexLeftovers(ctx)
	require.NoError(t, err)
	assert.Empty(t, leftovers, "a live repository is no leftover")

	// the ledger row is lost and the repository goes to the trash: only the index knows
	require.NoError(t, repo_model.DeleteCodeIndexerRows(ctx, repoID))
	_, err = db.GetEngine(ctx).Exec("UPDATE repository SET trashed_unix = 1 WHERE id = ?", repoID)
	require.NoError(t, err)
	assert.Empty(t, orphans(t))
	leftovers, err = IndexLeftovers(ctx)
	require.NoError(t, err)
	assert.Equal(t, []int64{repoID}, leftovers)

	n, err := PurgeOrphans(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	n, err = ReindexAll(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 1)

	require.NoError(t, index(git.DefaultContext, indexer, repoID, false))
	assert.Eventually(t, listed(false), 5*time.Second, 50*time.Millisecond, "dropped by the queue item")
	leftovers, err = IndexLeftovers(ctx)
	require.NoError(t, err)
	assert.Empty(t, leftovers)
}

func TestBleveLeftovers(t *testing.T) {
	unittest.PrepareTestEnv(t)
	idx := bleve.NewIndexer(t.TempDir())
	_, err := idx.Init(t.Context())
	require.NoError(t, err)
	defer idx.Close()
	testLeftovers(t, idx)
}

func TestZoektLeftovers(t *testing.T) {
	unittest.PrepareTestEnv(t)
	idx := zoekt.NewIndexer(t.TempDir())
	if _, err := idx.Init(t.Context()); err != nil {
		t.Skipf("zoekt is not available: %v", err)
	}
	defer idx.Close()
	testLeftovers(t, idx)
}

func TestESLeftovers(t *testing.T) {
	unittest.PrepareTestEnv(t)
	u := os.Getenv("TEST_INDEXER_CODE_ES_URL")
	if u == "" {
		t.Skip("TEST_INDEXER_CODE_ES_URL is not set")
	}
	idx := elasticsearch.NewIndexer(u, "gitea_codes_leftovers")
	_, err := idx.Init(t.Context())
	require.NoError(t, err)
	defer idx.Close()
	testLeftovers(t, idx)
}
