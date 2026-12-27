// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	backup_model "forgejo.org/models/backup"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage/storagetest"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	backup_service "forgejo.org/services/backup"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBackupPolicy(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		mockBackups(t)
		srv := storagetest.NewServer(t)
		defer test.MockVariableValue(&setting.BackupProfiles, map[string]*setting.Storage{"s3": srv.Storage("bkp", "")})()
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		admin := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteAdmin)
		const policies = "/api/v1/admin/backup/policies"

		create := api.CreateBackupPolicyOption{Name: "nightly", Orgs: []string{"org3"}, Schedule: "0 2 * * *", Profile: "s3", Prefix: "gd", Tier: "GLACIER"}
		MakeRequest(t, NewRequestWithJSON(t, "POST", policies, create).AddTokenAuth(getUserToken(t, "user2", auth_model.AccessTokenScopeWriteAdmin)), http.StatusForbidden)
		bad := create
		bad.Tier = "Archive" // an Azure tier on S3
		MakeRequest(t, NewRequestWithJSON(t, "POST", policies, bad).AddTokenAuth(admin), http.StatusUnprocessableEntity)
		bad = create
		bad.Repos = slices.Repeat([]string{"user2/repo1"}, backup_service.MaxScope) // with the organization, one too many
		MakeRequest(t, NewRequestWithJSON(t, "POST", policies, bad).AddTokenAuth(admin), http.StatusUnprocessableEntity)
		var p api.BackupPolicy
		DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", policies, create).AddTokenAuth(admin), http.StatusCreated), &p)
		assert.Equal(t, []string{"org3"}, p.Orgs)
		assert.Equal(t, "GLACIER", p.Tier)
		assert.True(t, p.Enabled)
		assert.Equal(t, backup_service.DefaultKeepRuns, p.KeepRuns)
		assert.Equal(t, 2, p.NextRun.Hour())
		unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "admin.backup_policy.created", TargetName: "nightly"})
		policyID := unittest.AssertExistsAndLoadBean(t, &backup_model.Policy{Name: "nightly"}).ID

		// a read-only admin token reads, never writes
		reader := getUserToken(t, "user1", auth_model.AccessTokenScopeReadAdmin)
		MakeRequest(t, NewRequest(t, "GET", policies).AddTokenAuth(reader), http.StatusOK)
		MakeRequest(t, NewRequest(t, "GET", policies+"/nightly/runs").AddTokenAuth(reader), http.StatusOK)
		other := create
		other.Name, other.Prefix = "other", "other"
		MakeRequest(t, NewRequestWithJSON(t, "POST", policies, other).AddTokenAuth(reader), http.StatusForbidden)
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", policies+"/nightly", api.EditBackupPolicyOption{}).AddTokenAuth(reader), http.StatusForbidden)
		MakeRequest(t, NewRequest(t, "POST", policies+"/nightly/runs").AddTokenAuth(reader), http.StatusForbidden)
		MakeRequest(t, NewRequest(t, "DELETE", policies+"/nightly").AddTokenAuth(reader), http.StatusForbidden)

		// a repository the organization gets after the policy was created is backed up
		repoA := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{Files: forgery.FilesInit{Readme: "Default"}})
		run := func() *backup_model.Run {
			t.Helper()
			text, extra := private.BackupRun(t.Context(), "nightly")
			require.False(t, extra.HasError(), extra.UserMsg)
			assert.Contains(t, text, "succeeded")
			runs, err := backup_model.FindRuns(t.Context(), unittest.AssertExistsAndLoadBean(t, &backup_model.Policy{Name: "nightly"}).ID, 1)
			require.NoError(t, err)
			return runs[0]
		}
		bundleKey := func(repo *repo_model.Repository) string {
			b, err := repo_model.GetLatestRepoBundle(t.Context(), repo.ID)
			require.NoError(t, err)
			require.NotNil(t, b)
			return fmt.Sprintf("gd/p%d/repos/%d/chain-%d/full-%d.bundle", policyID, repo.ID, b.ID, b.ID)
		}
		run1 := run()
		assert.Equal(t, 2, run1.ReposOK) // repo5 and repoA
		assert.Equal(t, 2, run1.ObjectsSent)
		assert.Equal(t, "GLACIER", srv.Object("bkp", bundleKey(repoA)).StorageClass)
		assert.NotNil(t, srv.Object("bkp", fmt.Sprintf("gd/p%d/%s", policyID, run1.Catalog)))

		repoB := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{Files: forgery.FilesInit{Readme: "Default"}})
		run2 := run()
		assert.Equal(t, 3, run2.ReposOK)
		assert.Equal(t, 1, run2.ObjectsSent) // only repoB's bundle
		assert.NotNil(t, srv.Object("bkp", bundleKey(repoB)))

		var runs []api.BackupRun
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", policies+"/nightly/runs").AddTokenAuth(admin), http.StatusOK), &runs)
		require.Len(t, runs, 2)
		assert.Equal(t, run2.ID, runs[0].ID)
		assert.Equal(t, "manual", runs[0].Trigger)
		assert.Equal(t, 1, runs[0].ObjectsSent)
		assert.NotNil(t, runs[0].Finished)

		// a manual run through the API is queued
		var queued []int64
		defer test.MockVariableValue(&backup_service.StartRun, func(id int64) error { queued = append(queued, id); return nil })()
		MakeRequest(t, NewRequest(t, "POST", policies+"/nightly/runs").AddTokenAuth(admin), http.StatusAccepted)
		assert.Len(t, queued, 1)
		MakeRequest(t, NewRequest(t, "POST", policies+"/missing/runs").AddTokenAuth(admin), http.StatusNotFound)

		tier := "DEEP_ARCHIVE"
		DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "PATCH", policies+"/nightly", api.EditBackupPolicyOption{Tier: &tier}).AddTokenAuth(admin), http.StatusOK), &p)
		assert.Equal(t, "DEEP_ARCHIVE", p.Tier)
		assert.Equal(t, []string{"org3"}, p.Orgs)
		schedule := "every night"
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", policies+"/nightly", api.EditBackupPolicyOption{Schedule: &schedule}).AddTokenAuth(admin), http.StatusUnprocessableEntity)

		// what a GET lists can be sent back, also for a repository that went to the trash meanwhile; none is added
		repos := []string{repoA.FullName()}
		DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "PATCH", policies+"/nightly", api.EditBackupPolicyOption{Repos: &repos}).AddTokenAuth(admin), http.StatusOK), &p)
		_, err := db.GetEngine(t.Context()).Exec("UPDATE repository SET trashed_unix = 1 WHERE id IN (?, ?)", repoA.ID, repoB.ID)
		require.NoError(t, err)
		var listed []api.BackupPolicy
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", policies).AddTokenAuth(admin), http.StatusOK), &listed)
		require.Len(t, listed, 1)
		DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "PATCH", policies+"/nightly", api.EditBackupPolicyOption{Repos: &listed[0].Repos, Orgs: &listed[0].Orgs}).AddTokenAuth(admin), http.StatusOK), &p)
		assert.Equal(t, []string{repoA.FullName()}, p.Repos)
		repos = []string{repoA.FullName(), repoB.FullName()}
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", policies+"/nightly", api.EditBackupPolicyOption{Repos: &repos}).AddTokenAuth(admin), http.StatusUnprocessableEntity)
		_, err = db.GetEngine(t.Context()).Exec("UPDATE repository SET trashed_unix = 0 WHERE id IN (?, ?)", repoA.ID, repoB.ID)
		require.NoError(t, err)

		var list []api.BackupPolicy
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", policies).AddTokenAuth(admin), http.StatusOK), &list)
		require.Len(t, list, 1)
		assert.Equal(t, "nightly", list[0].Name)

		MakeRequest(t, NewRequest(t, "DELETE", policies+"/nightly").AddTokenAuth(admin), http.StatusNoContent)
		unittest.AssertNotExistsBean(t, &backup_model.Run{ID: run1.ID})
		assert.NotNil(t, srv.Object("bkp", bundleKey(repoA)), "the target keeps its objects")
		_, extra := private.BackupRun(t.Context(), "nightly")
		assert.Equal(t, http.StatusNotFound, extra.StatusCode)
	})
}
