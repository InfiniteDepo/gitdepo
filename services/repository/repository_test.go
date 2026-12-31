// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLinkedRepository(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	testCases := []struct {
		name             string
		attachID         int64
		expectedRepo     *repo_model.Repository
		expectedUnitType unit.Type
	}{
		{"LinkedIssue", 1, &repo_model.Repository{ID: 1}, unit.TypeIssues},
		{"LinkedComment", 3, &repo_model.Repository{ID: 1}, unit.TypePullRequests},
		{"LinkedRelease", 9, &repo_model.Repository{ID: 1}, unit.TypeReleases},
		{"Notlinked", 10, nil, -1},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			attach, err := repo_model.GetAttachmentByID(db.DefaultContext, tc.attachID)
			require.NoError(t, err)
			repo, unitType, err := LinkedRepository(db.DefaultContext, attach)
			require.NoError(t, err)
			if tc.expectedRepo != nil {
				assert.Equal(t, tc.expectedRepo.ID, repo.ID)
			}
			assert.Equal(t, tc.expectedUnitType, unitType)
		})
	}
}

func TestConvertMirrorToNormalRepo(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	repo.IsMirror = true
	err := repo_model.UpdateRepositoryCols(db.DefaultContext, repo, "is_mirror")

	require.NoError(t, err)

	err = ConvertMirrorToNormalRepo(db.DefaultContext, repo)
	require.NoError(t, err)
	assert.False(t, repo.IsMirror)
}

// The runs that wait when a mirror becomes a normal repository were started by the mirror: they are cancelled.
func TestConvertMirrorCancelsRuns(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})
	require.True(t, repo.IsMirror)
	insert := func(status actions_model.Status, index int64) *actions_model.ActionRun {
		run := &actions_model.ActionRun{RepoID: repo.ID, OwnerID: repo.OwnerID, Index: index, WorkflowID: "sync.yml", TriggerUserID: repo.OwnerID, Ref: "refs/heads/master", Status: status}
		require.NoError(t, db.Insert(ctx, run))
		require.NoError(t, db.Insert(ctx, &actions_model.ActionRunJob{RunID: run.ID, RepoID: repo.ID, OwnerID: repo.OwnerID, Status: status, Handle: fmt.Sprint("mirror-run-", index)}))
		return run
	}
	waiting, done := insert(actions_model.StatusWaiting, 9001), insert(actions_model.StatusSuccess, 9002)

	require.NoError(t, ConvertMirrorToNormalRepo(ctx, repo))
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5}).IsMirror)
	assert.Equal(t, actions_model.StatusCancelled, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: waiting.ID}).Status)
	assert.Equal(t, actions_model.StatusCancelled, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{RunID: waiting.ID}).Status)
	assert.Equal(t, actions_model.StatusSuccess, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: done.ID}).Status)
}

// A sync that is running can still start runs: the conversion waits for it, and is refused while it doesn't end.
func TestConvertMirrorWaitsForSync(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.RepoStorage.MoveLockTimeout, 200*time.Millisecond)()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})
	run := &actions_model.ActionRun{RepoID: repo.ID, OwnerID: repo.OwnerID, Index: 9003, WorkflowID: "sync.yml", TriggerUserID: repo.OwnerID, Ref: "refs/heads/master", Status: actions_model.StatusWaiting}
	require.NoError(t, db.Insert(t.Context(), run))
	require.NoError(t, db.Insert(t.Context(), &actions_model.ActionRunJob{RunID: run.ID, RepoID: repo.ID, OwnerID: repo.OwnerID, Status: run.Status, Handle: "mirror-run-9003"}))

	_, endSync, err := repo_module.LockWriteWait(context.Background(), &repo_model.Repository{ID: repo.ID}) // as a sync holds it
	require.NoError(t, err)
	err = ConvertMirrorToNormalRepo(t.Context(), repo)
	require.ErrorIs(t, err, repo_model.ErrSwitchingStorage{RepoID: repo.ID}, "answered as a busy repository: try again")
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5}).IsMirror, "still a mirror")
	unittest.AssertExistsAndLoadBean(t, &repo_model.Mirror{RepoID: 5})
	assert.Equal(t, actions_model.StatusWaiting, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: run.ID}).Status)

	endSync()
	repo = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})
	require.NoError(t, ConvertMirrorToNormalRepo(t.Context(), repo))
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5}).IsMirror)
	assert.Equal(t, actions_model.StatusCancelled, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: run.ID}).Status)
}

// If the runs can't be cancelled, the repository stays a mirror, so the conversion can be tried again.
func TestConvertMirrorCancelFails(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})
	run := &actions_model.ActionRun{RepoID: repo.ID, OwnerID: repo.OwnerID, Index: 9004, WorkflowID: "sync.yml", TriggerUserID: repo.OwnerID, Ref: "refs/heads/master", Status: actions_model.StatusWaiting}
	require.NoError(t, db.Insert(t.Context(), run))
	require.NoError(t, db.Insert(t.Context(), &actions_model.ActionRunJob{RunID: run.ID, RepoID: repo.ID, OwnerID: repo.OwnerID, Status: run.Status, Handle: "mirror-run-9004"}))

	failed := errors.New("no cancel")
	restore := test.MockVariableValue(&cancelRun, func(context.Context, *actions_model.ActionRun) error { return failed })
	require.ErrorIs(t, ConvertMirrorToNormalRepo(t.Context(), repo), failed)
	restore()
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5}).IsMirror, "still a mirror")
	unittest.AssertExistsAndLoadBean(t, &repo_model.Mirror{RepoID: 5})

	repo = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})
	require.NoError(t, ConvertMirrorToNormalRepo(t.Context(), repo))
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5}).IsMirror)
	assert.Equal(t, actions_model.StatusCancelled, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: run.ID}).Status)
}

// While a storage move keeps the repository read-only, it stays a mirror.
func TestConvertMirrorReadOnlyMove(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})
	run := &actions_model.ActionRun{RepoID: repo.ID, OwnerID: repo.OwnerID, Index: 9005, WorkflowID: "sync.yml", TriggerUserID: repo.OwnerID, Ref: "refs/heads/master", Status: actions_model.StatusWaiting}
	require.NoError(t, db.Insert(t.Context(), run))
	require.NoError(t, db.Insert(t.Context(), &actions_model.ActionRunJob{RunID: run.ID, RepoID: repo.ID, OwnerID: repo.OwnerID, Status: run.Status, Handle: "mirror-run-9005"}))
	move := &repo_model.RepoMove{RepoID: repo.ID, Active: repo.ID, State: repo_model.RepoMoveCopying, ReadOnly: true}
	require.NoError(t, db.Insert(t.Context(), move))

	require.ErrorIs(t, ConvertMirrorToNormalRepo(t.Context(), repo), repo_model.ErrSwitchingStorage{RepoID: repo.ID, ReadOnly: true})
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5}).IsMirror, "still a mirror")
	unittest.AssertExistsAndLoadBean(t, &repo_model.Mirror{RepoID: 5})
	assert.Equal(t, actions_model.StatusWaiting, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: run.ID}).Status)

	_, err := db.DeleteByID[repo_model.RepoMove](t.Context(), move.ID)
	require.NoError(t, err)
	require.NoError(t, ConvertMirrorToNormalRepo(t.Context(), unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})))
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5}).IsMirror)
}
