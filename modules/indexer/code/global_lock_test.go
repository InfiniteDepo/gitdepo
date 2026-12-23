// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"context"
	"testing"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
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
			require.ErrorIs(t, index(t.Context(), nil, 1), errIndexBusy)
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

	require.NoError(t, updateIndexerStatus(ctx, paused, "aaa"))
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
