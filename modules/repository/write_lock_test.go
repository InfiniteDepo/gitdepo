// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repository

import (
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLockWrite(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.RepoStorage.MoveLockTimeout, 200*time.Millisecond)()

	t.Run("SharedAndRefreshed", func(t *testing.T) {
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
		repo.StorageShare, repo.StorageFolder = "stale", "stale.git"
		held, release, err := LockWrite(t.Context(), repo)
		require.NoError(t, err)
		defer release()
		// read again: the fixture records none (the legacy path of its names)
		assert.Empty(t, repo.StorageShare)
		assert.Empty(t, repo.StorageFolder)

		// a second holder doesn't wait for the first
		_, release2, err := LockWrite(t.Context(), repo)
		require.NoError(t, err)
		release2()

		// a nested change with the holding context holds nothing more
		nested, releaseNested, err := LockWrite(held, repo)
		require.NoError(t, err)
		assert.Equal(t, held, nested)
		releaseNested()
	})

	t.Run("SwitchingStorage", func(t *testing.T) {
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
		_, releaseSwitch, err := globallock.WLock(t.Context(), WriteLockKey(repo.ID))
		require.NoError(t, err)

		_, _, err = LockWrite(t.Context(), repo)
		require.ErrorIs(t, err, repo_model.ErrSwitchingStorage{RepoID: 1})
		assert.True(t, repo_model.IsErrSwitchingStorage(err))
		assert.Equal(t, repo_model.SwitchingStorageMessage, err.Error())

		// background work waits instead, and sees the location the switch recorded
		done := make(chan error, 1)
		go func() {
			_, release, err := LockWriteWait(t.Context(), repo)
			if err == nil {
				release()
			}
			done <- err
		}()
		select {
		case <-done:
			t.Fatal("LockWriteWait didn't wait for the switch")
		case <-time.After(300 * time.Millisecond):
		}
		_, err = db.GetEngine(t.Context()).Exec("UPDATE repository SET storage_share = 'u-2', storage_folder = '1.git' WHERE id = 1")
		require.NoError(t, err)
		releaseSwitch()
		require.NoError(t, <-done)
		assert.Equal(t, "u-2", repo.StorageShare)
		assert.Equal(t, "1.git", repo.StorageFolder)
	})

	t.Run("ReadOnlyMove", func(t *testing.T) {
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 2})
		held, release, err := LockWrite(t.Context(), repo)
		require.NoError(t, err)
		defer release()

		m := &repo_model.RepoMove{RepoID: repo.ID, ReadOnly: true, TargetShare: "u-2", TargetFolder: "2.git"}
		require.NoError(t, repo_model.InsertRepoMove(t.Context(), m))
		defer func() {
			_, err := db.GetEngine(t.Context()).ID(m.ID).Delete(new(repo_model.RepoMove))
			require.NoError(t, err)
		}()

		// every change is refused at once, with its own message
		_, _, err = LockWrite(t.Context(), repo)
		require.ErrorIs(t, err, repo_model.ErrSwitchingStorage{RepoID: 2, ReadOnly: true})
		assert.True(t, repo_model.IsErrSwitchingStorage(err))
		assert.Equal(t, repo_model.ReadOnlyMoveMessage, err.Error())
		assert.Equal(t, repo_model.ReadOnlyMoveRetryAfter, err.(repo_model.ErrSwitchingStorage).RetryAfter())

		// a change already holding the lock (a push's hooks) goes on, and so does background work
		_, releaseNested, err := LockWrite(held, repo)
		require.NoError(t, err)
		releaseNested()
		_, releaseWait, err := LockWriteWait(t.Context(), repo)
		require.NoError(t, err)
		releaseWait()

		// not once the move ended
		m.State = repo_model.RepoMoveDone
		require.NoError(t, repo_model.UpdateRepoMove(t.Context(), m, []string{repo_model.RepoMoveQueued}))
		_, release2, err := LockWrite(t.Context(), repo)
		require.NoError(t, err)
		release2()
	})
}
