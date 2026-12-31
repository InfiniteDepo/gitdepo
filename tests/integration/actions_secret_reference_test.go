// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"testing"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/test"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/services/externalsecret/externalsecrettest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestActionsSecretReference(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		fake := externalsecrettest.New(t)
		fake.Set("db-password", "", "hunter2-from-vault")
		since := auditMaxID(t)

		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		repo := createFetchTaskTestRepository(t, user2, "uses-db.yml", `
on:
  push:
jobs:
  job1:
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ secrets.DB }}
  job2:
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ secrets.DB }}
`)

		// site administration: a connection and a grant for the repository
		admin := loginUser(t, "user1")
		admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/actions/key-vault/connections", map[string]string{
			"name": "prod", "cloud": "public", "tenant_id": "tenant-1", "client_id": "client-1",
			"vaults": "https://kv1.vault.azure.net", "client_secret": "s3cret-of-the-principal",
		}), http.StatusSeeOther)
		conn := unittest.AssertExistsAndLoadBean(t, &secret_model.AzureConnection{Name: "prod"})
		page := admin.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/admin/actions/key-vault/connections/%d", conn.ID)), http.StatusOK).Body.String()
		assert.NotContains(t, page, "s3cret-of-the-principal")
		assert.NotContains(t, page, conn.ClientSecret)
		admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/actions/key-vault/grants", map[string]string{
			"vault_choice": fmt.Sprintf("%d https://kv1.vault.azure.net", conn.ID), "secret_pattern": "db-*", "scope": repo.FullName(),
		}), http.StatusSeeOther)
		grant := unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceGrant{ConnectionID: conn.ID, RepoID: repo.ID})
		assert.Contains(t, admin.MakeRequest(t, NewRequest(t, "GET", "/admin/actions/key-vault"), http.StatusOK).Body.String(), repo.FullName())

		// the owner: only what a grant allows
		session := loginUser(t, user2.Name)
		link := repo.Link() + "/settings/actions/secrets"
		assert.Contains(t, session.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK).Body.String(), "add-secret-reference-modal")
		resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", link, map[string]string{
			"name": "OTHER", "grant_id": fmt.Sprint(grant.ID), "ref_name": "api-key",
		}), http.StatusBadRequest)
		assert.Contains(t, resp.Body.String(), "No grant allows")
		session.MakeRequest(t, NewRequestWithValues(t, "POST", link, map[string]string{
			"name": "DB", "grant_id": fmt.Sprint(grant.ID), "ref_name": "db-password",
		}), http.StatusOK)
		s := unittest.AssertExistsAndLoadBean(t, &secret_model.Secret{RepoID: repo.ID, Name: "DB"})
		require.NotNil(t, s.Reference)
		assert.Contains(t, session.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK).Body.String(), "secret db-password")
		for _, job := range []string{"job1", "job2"} {
			session.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/tick", map[string]string{
				"workflow": tickWorkflowPath, "job": job, "secret_id": fmt.Sprint(s.ID), "on": "true",
			}), http.StatusSeeOther)
		}

		// the job gets the value like a stored secret
		runner := newMockRunner()
		runner.registerAsRepoRunner(t, user2.Name, repo.Name, "mock-runner", []string{"ubuntu-latest"})

		// once a request's time to resolve references is used up, a job with references is left waiting, not failed,
		// and the runner is told to ask again
		jobStatuses := func() []actions_model.Status {
			var jobs []*actions_model.ActionRunJob
			require.NoError(t, db.GetEngine(t.Context()).Where("repo_id = ?", repo.ID).OrderBy("id").Find(&jobs))
			statuses := make([]actions_model.Status, 0, len(jobs))
			for _, j := range jobs {
				statuses = append(statuses, j.Status)
			}
			return statuses
		}
		waiting := jobStatuses()
		require.Equal(t, []actions_model.Status{actions_model.StatusWaiting, actions_model.StatusWaiting}, waiting)
		func() {
			defer test.MockVariableValue(&actions_service.ResolveBudget, 0)()
			got, additional := runner.maybeFetchTaskWithTaskCapacity(t, 2)
			assert.Nil(t, got)
			assert.Empty(t, additional)
			assert.Zero(t, runner.lastTasksVersion)
		}()
		assert.Equal(t, waiting, jobStatuses())
		assert.Empty(t, fake.Gets())

		task := runner.fetchTask(t)
		assert.Equal(t, "hunter2-from-vault", task.Secrets["DB"])
		assert.Equal(t, "s3cret-of-the-principal", fake.SignIns()[0].Get("client_secret"))

		// a revoked grant fails the next job, with a reason and without the vault's text
		admin.MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("/admin/actions/key-vault/grants/%d/delete", grant.ID)), http.StatusSeeOther)
		runner.lastTasksVersion = 0
		assert.Nil(t, runner.maybeFetchTask(t))
		var job2 actions_model.ActionRunJob
		has, err := db.GetEngine(t.Context()).Where("repo_id = ? AND job_id = ?", repo.ID, "job2").Get(&job2)
		require.NoError(t, err)
		require.True(t, has)
		assert.Equal(t, actions_model.StatusFailure, job2.Status)
		failed := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: job2.TaskID})
		assert.Equal(t, actions_model.StatusFailure, failed.Status)
		r, err := actions_module.OpenLogs(t.Context(), failed.LogInStorage, failed.LogFilename)
		require.NoError(t, err)
		logText, err := io.ReadAll(r)
		r.Close()
		require.NoError(t, err)
		// the repository is public: the log doesn't name the secret
		assert.Contains(t, string(logText), "Key vault secret 1 of this job, a repository secret, could not be read: no grant allows this reference here")
		assert.Contains(t, string(logText), `Settings > Actions > Secrets, "Key Vault access"`)
		assert.NotContains(t, string(logText), "audit log")
		assert.NotContains(t, string(logText), "DB")

		// the connection: renamed (the client secret kept), tested, deleted with its grants
		connLink := fmt.Sprintf("/admin/actions/key-vault/connections/%d", conn.ID)
		admin.MakeRequest(t, NewRequestWithValues(t, "POST", connLink, map[string]string{
			"name": "production", "cloud": "public", "tenant_id": "tenant-1", "client_id": "client-1", "vaults": "https://kv1.vault.azure.net",
		}), http.StatusSeeOther)
		renamed := unittest.AssertExistsAndLoadBean(t, &secret_model.AzureConnection{ID: conn.ID})
		assert.Equal(t, "production", renamed.Name)
		assert.Equal(t, conn.ClientSecret, renamed.ClientSecret)
		admin.MakeRequest(t, NewRequest(t, "POST", connLink+"/test"), http.StatusSeeOther)
		assert.Contains(t, admin.MakeRequest(t, NewRequest(t, "GET", connLink), http.StatusOK).Body.String(), "every vault answered it")
		admin.MakeRequest(t, NewRequest(t, "POST", connLink+"/delete"), http.StatusSeeOther)
		unittest.AssertNotExistsBean(t, &secret_model.AzureConnection{ID: conn.ID})

		// audit: the admin changes, the reference and each resolution, never a value or a credential
		var actions []string
		require.NoError(t, db.GetEngine(t.Context()).Table("audit_event").Where("id > ? AND (action LIKE ? OR action LIKE ? OR action LIKE ? OR action = ? OR action = ?)", since,
			"admin.azure_connection.%", "admin.secret_reference_grant.%", "activity.%_secret.resolved", "repo.actions_secret.created", "activity.azure_connection.tested").OrderBy("id").Cols("action").Find(&actions))
		assert.Equal(t, []string{
			"admin.azure_connection.created", "admin.secret_reference_grant.created", "repo.actions_secret.created",
			"activity.actions_secret.resolved", "admin.secret_reference_grant.deleted", "activity.actions_secret.resolved",
			"admin.azure_connection.updated", "activity.azure_connection.tested", "admin.azure_connection.deleted",
		}, actions)
		var results []string
		require.NoError(t, db.GetEngine(t.Context()).Table("audit_event").Where("id > ? AND action = ?", since, "activity.actions_secret.resolved").OrderBy("id").Cols("result").Find(&results))
		assert.Equal(t, []string{audit_model.ResultSuccess, audit_model.ResultFailure}, results)
		assertNoSecretIn(t, since, "hunter2-from-vault", "s3cret-of-the-principal", externalsecrettest.VaultErrorText)
	})
}

// A repository's grant names the owner (and project) it was made for: after a transfer it allows nothing, so a job
// fails and no new reference can be made, and deleting the repository deletes the grant.
func TestActionsSecretReferenceRepoTransfer(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		fake := externalsecrettest.New(t)
		fake.Set("db-password", "", "hunter2-from-vault")

		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		repo := createFetchTaskTestRepository(t, user2, "uses-db.yml", `
on:
  push:
jobs:
  job1:
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ secrets.DB }}
`)
		admin := loginUser(t, "user1")
		admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/actions/key-vault/connections", map[string]string{
			"name": "moving", "cloud": "public", "tenant_id": "tenant-1", "client_id": "client-1",
			"vaults": "https://kv1.vault.azure.net", "client_secret": "s3cret-of-the-principal",
		}), http.StatusSeeOther)
		conn := unittest.AssertExistsAndLoadBean(t, &secret_model.AzureConnection{Name: "moving"})
		admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/actions/key-vault/grants", map[string]string{
			"vault_choice": fmt.Sprintf("%d https://kv1.vault.azure.net", conn.ID), "secret_pattern": "db-*", "scope": repo.FullName(),
		}), http.StatusSeeOther)
		grant := unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceGrant{ConnectionID: conn.ID, RepoID: repo.ID})
		assert.Equal(t, user2.ID, grant.OwnerID)

		session := loginUser(t, user2.Name)
		session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/settings/actions/secrets", map[string]string{
			"name": "DB", "grant_id": fmt.Sprint(grant.ID), "ref_name": "db-password",
		}), http.StatusOK)
		webTick(t, session, repo, unittest.AssertExistsAndLoadBean(t, &secret_model.Secret{RepoID: repo.ID, Name: "DB"}).ID, true, http.StatusSeeOther)

		// a repository's runner moves with it; user2 owns org3, so the transfer is immediate
		runner := newMockRunner()
		runner.registerAsRepoRunner(t, user2.Name, repo.Name, "mock-runner", []string{"ubuntu-latest"})
		session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/settings", map[string]string{
			"action": "transfer", "repo_name": repo.FullName(), "new_owner_name": "org3",
		}), http.StatusSeeOther)
		moved := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
		require.EqualValues(t, 3, moved.OwnerID)
		// the grant was made for the repository at user2: it doesn't follow it, or come back if it returns
		unittest.AssertNotExistsBean(t, &secret_model.ReferenceGrant{ID: grant.ID})

		assert.Nil(t, runner.maybeFetchTask(t))
		var job actions_model.ActionRunJob
		has, err := db.GetEngine(t.Context()).Where("repo_id = ? AND job_id = ?", repo.ID, "job1").Get(&job)
		require.NoError(t, err)
		require.True(t, has)
		assert.Equal(t, actions_model.StatusFailure, job.Status)
		assert.Empty(t, fake.Gets(), "the vault is never asked")

		resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", moved.Link()+"/settings/actions/secrets", map[string]string{
			"name": "DB2", "grant_id": fmt.Sprint(grant.ID), "ref_name": "db-password",
		}), http.StatusBadRequest)
		assert.Contains(t, resp.Body.String(), "No grant allows")

		// a grant of the repository at its new owner goes when the repository is deleted
		regrant := &secret_model.ReferenceGrant{ConnectionID: conn.ID, Vault: "https://kv1.vault.azure.net", SecretPattern: "db-*", OwnerID: moved.OwnerID, RepoID: moved.ID}
		require.NoError(t, secret_model.InsertGrant(t.Context(), regrant))
		session.MakeRequest(t, NewRequestWithValues(t, "POST", moved.Link()+"/settings", map[string]string{
			"action": "delete", "repo_name": moved.FullName(),
		}), http.StatusSeeOther)
		unittest.AssertNotExistsBean(t, &secret_model.ReferenceGrant{ID: regrant.ID})
	})
}
