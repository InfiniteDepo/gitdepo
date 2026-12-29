// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"fmt"
	"testing"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"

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
