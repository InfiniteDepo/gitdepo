// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repository

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/gitrepo"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Renames, project moves and transfers keep a repository usable in both layouts; only a legacy repository's
// directories follow its names, a by-id repository never moves.
func TestStorageLocationRenames(t *testing.T) {
	for _, layout := range []string{setting.RepoStorageLegacy, setting.RepoStorageByID} {
		t.Run(layout, func(t *testing.T) {
			unittest.PrepareTestEnv(t)
			defer test.MockVariableValue(&setting.RepoStorage.Layout, layout)()
			defer test.MockVariableValue(&setting.RepoStorage.SharesRoot, "")()
			ctx := audit_model.WithSystem(t.Context(), "test")
			admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
			user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
			org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
			pay, err := repo_model.CreateRepoGroup(ctx, org3, "pay", "")
			require.NoError(t, err)

			repo, err := CreateRepositoryDirectly(ctx, admin, org3, CreateRepoOptions{Name: "api", AutoInit: true, Readme: "Default"})
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(repo.WikiPath(), os.ModePerm))
			first := reloadRepo(t, repo.ID).RepoPath()
			if layout == setting.RepoStorageByID {
				assert.Equal(t, filepath.Join(setting.RepoRootPath, ".shares", "o-3-direct", strconv.FormatInt(repo.ID, 10)+".git"), first)
			} else {
				assert.Equal(t, filepath.Join(setting.RepoRootPath, "org3", "api.git"), first)
			}

			check := func(t *testing.T) *repo_model.Repository {
				t.Helper()
				repo := reloadRepo(t, repo.ID)
				if layout == setting.RepoStorageByID {
					assert.Equal(t, first, repo.RepoPath(), "the data never moves")
				} else {
					assert.Equal(t, repo_model.LegacyStorageFolder(repo.OwnerName, repo.GroupName, repo.Name), repo.StorageFolder)
					assert.Equal(t, filepath.Join(setting.RepoRootPath, filepath.FromSlash(strings.ToLower(repo.FullName()))+".git"), repo.RepoPath())
				}
				assertDir(t, true, repo.WikiPath())
				gitRepo, err := gitrepo.OpenRepository(ctx, repo)
				require.NoError(t, err)
				defer gitRepo.Close()
				_, err = gitRepo.GetBranchCommit(repo.DefaultBranch)
				require.NoError(t, err)
				return repo
			}

			require.NoError(t, ChangeRepositoryName(ctx, admin, check(t), "api2"))
			require.NoError(t, MoveRepository(ctx, admin, check(t), pay.ID))
			check(t)
			require.NoError(t, RenameRepoGroup(ctx, org3, pay, "payments"))
			require.NoError(t, MoveRepository(ctx, admin, check(t), 0))
			require.NoError(t, TransferOwnership(ctx, admin, user2, check(t), nil))
			assert.Equal(t, "user2/api2", check(t).FullName())
			unittest.CheckConsistencyFor(t, &user_model.User{}, &repo_model.Repository{})
			// a restore from the trash under a new name and owner (the caller's restore of the row isn't part of it)
			require.NoError(t, TrashRepository(ctx, admin, check(t)))
			require.NoError(t, MoveTrashedRepository(ctx, admin, org3, reloadRepo(t, repo.ID), "api3"))
			repo = check(t)
			assert.Equal(t, "org3/api3", repo.FullName())
			if layout == setting.RepoStorageByID {
				assertDir(t, false, filepath.Join(setting.RepoRootPath, "org3", "api3.git"))
			}
		})
	}
}

// A creation that fails after making its directory removes it by the path it computed (the rolled-back row can't be
// found any more), so nothing is left that blocks the name or, by id, the next repository given that ID.
func TestStorageLocationFailedCreation(t *testing.T) {
	for _, layout := range []string{setting.RepoStorageLegacy, setting.RepoStorageByID} {
		t.Run(layout, func(t *testing.T) {
			unittest.PrepareTestEnv(t)
			defer test.MockVariableValue(&setting.RepoStorage.Layout, layout)()
			defer test.MockVariableValue(&setting.RepoStorage.SharesRoot, "")()
			ctx := audit_model.WithSystem(t.Context(), "test")
			user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
			template := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1}) // has labels

			dirs := func() []string {
				byID, err := filepath.Glob(filepath.Join(setting.RepoSharesRoot(), "*", "*"))
				require.NoError(t, err)
				legacy, err := filepath.Glob(filepath.Join(setting.RepoRootPath, "user2", "failed*"))
				require.NoError(t, err)
				return append(byID, legacy...)
			}
			before := dirs()

			// every label insert fails, after the repository's directory is made
			require.NoError(t, repo_module.LoadRepoConfig())
			_, err := db.GetEngine(ctx).Exec("CREATE TRIGGER fail_label BEFORE INSERT ON label BEGIN SELECT RAISE(ABORT, 'no labels'); END")
			require.NoError(t, err)
			t.Cleanup(func() { _, _ = db.GetEngine(db.DefaultContext).Exec("DROP TRIGGER IF EXISTS fail_label") })
			_, err = CreateRepositoryDirectly(ctx, user2, user2, CreateRepoOptions{Name: "failed", AutoInit: true, Readme: "Default", IssueLabels: "Default"})
			require.ErrorContains(t, err, "no labels")
			_, err = GenerateRepository(ctx, user2, user2, template, GenerateRepoOptions{Name: "failed2", IssueLabels: true})
			require.ErrorContains(t, err, "no labels")
			_, err = db.GetEngine(ctx).Exec("DROP TRIGGER fail_label")
			require.NoError(t, err)
			assert.Equal(t, before, dirs(), "no directory left behind")

			repo, err := CreateRepositoryDirectly(ctx, user2, user2, CreateRepoOptions{Name: "failed", AutoInit: true, Readme: "Default", IssueLabels: "Default"})
			require.NoError(t, err)
			assert.DirExists(t, repo.RepoPath())
			_, err = GenerateRepository(ctx, user2, user2, template, GenerateRepoOptions{Name: "failed2", IssueLabels: true})
			require.NoError(t, err)
		})
	}
}

// A corrupt location never names another directory: deleting a repository whose row points at its owner's
// directory removes nothing of the owner's.
func TestStorageLocationCorruptDelete(t *testing.T) {
	unittest.PrepareTestEnv(t)
	ctx := audit_model.WithSystem(t.Context(), "test")
	user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	repo, err := CreateRepositoryDirectly(ctx, user2, user2, CreateRepoOptions{Name: "corrupt"})
	require.NoError(t, err)
	repo1 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	require.DirExists(t, repo1.RepoPath())

	_, err = db.GetEngine(ctx).Exec("UPDATE repository SET storage_share = '', storage_folder = 'user2' WHERE id = ?", repo.ID)
	require.NoError(t, err)
	require.NoError(t, DeleteRepositoryDirectly(ctx, repo.ID, DeleteRepositoryOpts{}))
	assert.DirExists(t, repo1.RepoPath(), "the owner's other repositories are still there")
}
