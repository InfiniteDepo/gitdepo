// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"context"
	"fmt"
	"testing"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock/globallocktest"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A run for a repository that another holder indexes returns at once as busy, so the queue retries it instead of
// a worker waiting for it.
func TestIndexBusyWhileOtherHolderIndexes(t *testing.T) {
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			release := globallocktest.Hold(t, globallocktest.OtherHolder(t, backend), "code_indexer_1")
			require.ErrorIs(t, index(t.Context(), nil, 1, false), errIndexBusy)
			release()
			ok, _, relock, err := globallocktest.OtherHolder(t, backend).TryLock(t.Context(), "code_indexer_1")
			require.NoError(t, err)
			require.True(t, ok, "the busy run left the lock free")
			relock()
		})
	}
}

// A run that finds the status changed meanwhile (it held the lock past its lease) drops the repository's index and
// queues it for a full index, as its documents and the other run's may be mixed.
func TestIndexerStatusChangedMeanwhileResets(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	defer test.MockVariableValue(&indexerQueue, queue.CreateUniqueQueue[*internal.IndexerData](ctx, "code_indexer_reset_test", nil))()
	var deleted []int64
	var stub internal.Indexer = deleteRecorder{deleted: &deleted}
	old := globalIndexer.Load()
	globalIndexer.Store(&stub)
	defer globalIndexer.Store(old)

	paused, err := repo_model.GetRepositoryByID(ctx, 1)
	require.NoError(t, err)
	_, err = repo_model.GetIndexerStatus(ctx, paused, repo_model.RepoIndexerTypeCode)
	require.NoError(t, err)
	newer, err := repo_model.GetRepositoryByID(ctx, 1)
	require.NoError(t, err)
	require.NoError(t, updateIndexerStatus(ctx, newer, "bbb"))
	unittest.AssertExistsIf(t, true, &repo_model.RepoIndexerStatus{RepoID: 1, IndexerType: repo_model.RepoIndexerTypeCode, CommitSha: "bbb"})

	require.ErrorIs(t, updateIndexerStatus(ctx, paused, "aaa"), errIndexReset)
	unittest.AssertExistsIf(t, false, &repo_model.RepoIndexerStatus{RepoID: 1, IndexerType: repo_model.RepoIndexerTypeCode})
	assert.Equal(t, []int64{1}, deleted, "the documents are dropped")
}

// deleteRecorder is an indexer that only records which repositories it dropped.
type deleteRecorder struct {
	internal.Indexer
	deleted *[]int64
}

func (d deleteRecorder) Delete(_ context.Context, repoID int64) error {
	*d.deleted = append(*d.deleted, repoID)
	return nil
}

// statusThief is an indexer during whose indexing another run stores its status: the run's CAS then fails.
type statusThief struct {
	deleteRecorder
}

func (s statusThief) steal(ctx context.Context, repoID int64) error {
	_, err := db.GetEngine(ctx).Where("repo_id = ? AND indexer_type = ?", repoID, repo_model.RepoIndexerTypeCode).Delete(new(repo_model.RepoIndexerStatus))
	if err == nil {
		err = db.Insert(ctx, &repo_model.RepoIndexerStatus{RepoID: repoID, IndexerType: repo_model.RepoIndexerTypeCode, CommitSha: "another run"})
	}
	return err
}

func (s statusThief) Index(ctx context.Context, repo *repo_model.Repository, _, _ string, _ bool, _ *internal.RepoChanges) error {
	return s.steal(ctx, repo.ID)
}

func (s statusThief) DeleteBranch(context.Context, int64, string) error { return nil }

type branchStatusThief struct{ statusThief }

func (s branchStatusThief) IndexBranches(ctx context.Context, repo *repo_model.Repository, _ string, _ []internal.BranchFiles) error {
	return s.steal(ctx, repo.ID)
}

// A run whose index was reset stops there: it writes no branch rows, which would make the queued full index skip
// those branches.
func TestIndexResetWritesNoBranchRows(t *testing.T) {
	for _, branchIndexer := range []bool{false, true} {
		t.Run(fmt.Sprintf("branch indexer=%v", branchIndexer), func(t *testing.T) {
			unittest.PrepareTestEnv(t)
			ctx := t.Context()
			defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
			defer test.MockVariableValue(&indexerQueue, queue.CreateUniqueQueue[*internal.IndexerData](ctx, "code_indexer_reset_branches_test", nil))()
			var deleted []int64
			thief := statusThief{deleteRecorder: deleteRecorder{deleted: &deleted}}
			var idx internal.Indexer = thief
			if branchIndexer {
				idx = branchStatusThief{thief}
			}
			old := globalIndexer.Load()
			globalIndexer.Store(&idx)
			defer globalIndexer.Store(old)
			setPatterns(t, 1, "branch2")

			require.NoError(t, index(git.DefaultContext, idx, 1, false))
			assert.Equal(t, []int64{1}, deleted, "reset")
			stored, err := repo_model.GetIndexerBranches(ctx, 1)
			require.NoError(t, err)
			assert.Empty(t, stored)
		})
	}
}
