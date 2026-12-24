// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo_test

import (
	"path/filepath"
	"testing"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/builder"
)

func TestRepoPathFromStorageLocation(t *testing.T) {
	defer test.MockVariableValue(&setting.RepoRootPath, t.TempDir())()
	defer test.MockVariableValue(&setting.RepoStorage.SharesRoot, "")()

	repo := &repo_model.Repository{ID: 7, OwnerName: "Org3", Name: "API", GroupID: 4, GroupName: "Pay"}
	assert.Equal(t, filepath.Join(setting.RepoRootPath, "org3", "pay", "api.git"), repo.RepoPath(), "no location recorded yet")

	repo.StorageShare, repo.StorageFolder = "p-4", "7.git"
	assert.Equal(t, filepath.Join(setting.RepoRootPath, ".shares", "p-4", "7.git"), repo.RepoPath())
	assert.Equal(t, filepath.Join(setting.RepoRootPath, ".shares", "p-4", "7.wiki.git"), repo.WikiPath())
	repo.OwnerName, repo.GroupName, repo.Name = "renamed", "other", "renamed"
	repo.FollowNames()
	assert.Equal(t, "7.git", repo.StorageFolder, "a by-id folder never follows the names")

	repo.StorageShare, repo.StorageFolder = "", "somewhere/else.git"
	assert.Equal(t, filepath.Join(setting.RepoRootPath, "somewhere", "else.git"), repo.RepoPath(), "the recorded folder, not the names")
	repo.FollowNames()
	assert.Equal(t, "renamed/other/renamed.git", repo.StorageFolder)
}

func TestRepoPathOfInvalidLocation(t *testing.T) {
	defer test.MockVariableValue(&setting.RepoRootPath, t.TempDir())()
	defer test.MockVariableValue(&setting.RepoStorage.SharesRoot, "")()

	for _, loc := range [][2]string{
		{"", "user2"},             // the owner's directory
		{"", "user2/../org3.git"}, // outside its place
		{"", "/etc/x.git"},        // absolute
		{"", ".shares"},           // the shares
		{"../x", "1.git"},         // a share outside the shares root
		{"u-2", "."},              // the share itself
		{"U-2", "1.git"},          // a share gitdepo never creates
		{"u-2", `..\1.git`},       // a backslash
		{"u-2", ".hidden/1.git"},  // hidden
	} {
		repo := &repo_model.Repository{ID: 1, OwnerName: "user2", Name: "repo1", StorageShare: loc[0], StorageFolder: loc[1]}
		assert.Equal(t, repostorage.InvalidPath(), repo.RepoPath(), "%q", loc)
		assert.NoDirExists(t, repo.RepoPath())
		assert.NotEqual(t, repo.RepoPath(), repo.WikiPath())
	}
}

func TestByIDShare(t *testing.T) {
	org := &user_model.User{ID: 3, Type: user_model.UserTypeOrganization}
	user := &user_model.User{ID: 2}
	assert.Equal(t, "p-9", repo_model.ByIDShare(org, &repo_model.RepoGroup{ID: 9}))
	assert.Equal(t, "p-9-o3", repo_model.ByIDShare(org, &repo_model.RepoGroup{ID: 9, Share: "p-9-o3"}))
	assert.Equal(t, "o-3-direct", repo_model.ByIDShare(org, nil))
	assert.Equal(t, "u-2", repo_model.ByIDShare(user, nil))
}

func TestAssignStorageLocation(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.RepoRootPath, t.TempDir())()
	defer test.MockVariableValue(&setting.RepoStorage.SharesRoot, "")()
	ctx := db.DefaultContext
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

	reload := func(id int64) *repo_model.Repository {
		return unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: id})
	}

	t.Run("legacy", func(t *testing.T) {
		defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageLegacy)()
		repo := reload(3)
		require.NoError(t, repo_model.AssignStorageLocation(ctx, org3, repo, false))
		repo = reload(3)
		assert.Empty(t, repo.StorageShare)
		assert.Equal(t, "org3/repo3.git", repo.StorageFolder)
	})

	t.Run("by-id", func(t *testing.T) {
		defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
		repo := reload(3)
		require.NoError(t, repo_model.AssignStorageLocation(ctx, org3, repo, false))
		repo = reload(3)
		assert.Equal(t, "o-3-direct", repo.StorageShare)
		assert.Equal(t, "3.git", repo.StorageFolder)
		assert.DirExists(t, filepath.Join(setting.RepoRootPath, ".shares", "o-3-direct"), "the share is created")

		repo = reload(1)
		require.NoError(t, repo_model.AssignStorageLocation(ctx, user2, repo, false))
		assert.Equal(t, "u-2", reload(1).StorageShare)

		repo = reload(2)
		require.NoError(t, repo_model.AssignStorageLocation(ctx, user2, repo, true))
		repo = reload(2)
		assert.Empty(t, repo.StorageShare, "an adopted repository stays where its files are")
		assert.Equal(t, "user2/repo2.git", repo.StorageFolder)
	})
}

func TestSyncLegacyStorageFolders(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext

	_, err := db.GetEngine(ctx).Exec("UPDATE repository SET storage_share = 'u-2', storage_folder = '1.git' WHERE id = 1")
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).Exec("UPDATE repository SET storage_folder = 'user2/repo2.git' WHERE id = 2")
	require.NoError(t, err)
	require.NoError(t, repo_model.UpdateRepositoryOwnerName(ctx, "user2", "user2renamed"))

	repo1 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	assert.Equal(t, "1.git", repo1.StorageFolder, "a by-id repository doesn't move")
	repo2 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 2})
	assert.Equal(t, "user2renamed/repo2.git", repo2.StorageFolder, "a legacy repository follows its owner's name")

	require.NoError(t, repo_model.SyncLegacyStorageFolders(ctx, builder.Eq{"id": 3}))
	assert.Equal(t, "org3/repo3.git", unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3}).StorageFolder,
		"an unrecorded legacy folder is recorded")
}
