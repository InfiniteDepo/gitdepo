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
}
