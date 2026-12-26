// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/services/repobundle"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoBundleRestoreProjectAPI(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		testRepoBundleRestoreProjectAPI(t)
	})
}

func testRepoBundleRestoreProjectAPI(t *testing.T) {
	mockBackups(t)
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	project, err := repo_model.CreateRepoGroup(ctx, org3, "pay", "")
	require.NoError(t, err)
	repo, err := repo_service.CreateRepositoryDirectly(ctx, admin, org3, repo_service.CreateRepoOptions{
		Name: "web", GroupID: project.ID, DefaultBranch: "main", ObjectFormatName: git.Sha1ObjectFormat.Name(),
	})
	require.NoError(t, err)
	tree := gitIn(t, repo.RepoPath(), "mktree")
	sha := gitIn(t, repo.RepoPath(), "-c", "user.name=a", "-c", "user.email=a@example.com", "commit-tree", tree, "-m", "first")
	gitIn(t, repo.RepoPath(), "update-ref", "refs/heads/main", sha)
	_, err = repobundle.Export(ctx, repo)
	require.NoError(t, err)
	require.NoError(t, repo_service.DeleteRepositoryDirectly(ctx, repo.ID, repo_service.DeleteRepositoryOpts{}))

	endpoint := "/api/v1/admin/repo-bundles/restore-project"
	opts := api.RestoreProjectRepoBundlesOption{ProjectID: project.ID, DryRun: true}
	userToken := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteAdmin)
	MakeRequest(t, NewRequestWithJSON(t, "POST", endpoint, opts).AddTokenAuth(userToken), http.StatusForbidden)

	adminToken := getUserToken(t, admin.Name, auth_model.AccessTokenScopeWriteAdmin)
	var report api.ProjectRepoBundleRestoreReport
	DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", endpoint, opts).AddTokenAuth(adminToken), http.StatusOK), &report)
	require.Len(t, report.Repos, 1)
	assert.True(t, report.DryRun)
	assert.Equal(t, repobundle.ActionCreate, report.Repos[0].Action)
	assert.Equal(t, "org3/pay/web", report.Repos[0].Target)
	assert.NotNil(t, report.Repos[0].BundleCreated)
	unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: org3.ID, GroupID: project.ID, LowerName: "web"})

	opts.DryRun = false
	t.Run("maintenance", func(t *testing.T) {
		defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
		// a dry run reads only; a real run is refused by the restore itself, as on the command line
		dry := opts
		dry.DryRun = true
		MakeRequest(t, NewRequestWithJSON(t, "POST", endpoint, dry).AddTokenAuth(adminToken), http.StatusOK)
		MakeRequest(t, NewRequestWithJSON(t, "POST", endpoint, opts).AddTokenAuth(adminToken), http.StatusForbidden)
		_, err := repobundle.RestoreProject(ctx, admin, repobundle.ProjectRestoreOptions{GroupID: project.ID})
		require.ErrorIs(t, err, util.ErrPermissionDenied)
		unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: org3.ID, GroupID: project.ID, LowerName: "web"})
	})

	t.Run("command line dry run", func(t *testing.T) {
		text, extra := private.RestoreProjectRepoBundles(t.Context(), private.RepoBundleProjectRestoreParams{
			Doer: admin.Name, ProjectID: project.ID, DryRun: true,
		})
		require.False(t, extra.HasError(), extra.UserMsg)
		assert.Contains(t, text, "create org3/pay/web")
		_, extra = private.RestoreProjectRepoBundles(t.Context(), private.RepoBundleProjectRestoreParams{
			Doer: "user2", ProjectID: project.ID, DryRun: true,
		})
		assert.Equal(t, "--doer must be a site administrator", extra.UserMsg)
	})

	DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", endpoint, opts).AddTokenAuth(adminToken), http.StatusOK), &report)
	require.Len(t, report.Repos, 1)
	assert.True(t, report.Repos[0].Done)
	restored := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: report.Repos[0].NewRepoID})
	assert.Equal(t, project.ID, restored.GroupID)
	assert.Equal(t, sha, bundleRefs(t, restored.RepoPath())["refs/heads/main"])
	unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{RepoID: repo.ID, OwnerID: org3.ID, GroupID: project.ID})

	opts.ProjectID = 1 << 40
	MakeRequest(t, NewRequestWithJSON(t, "POST", endpoint, opts).AddTokenAuth(adminToken), http.StatusNotFound)
}
