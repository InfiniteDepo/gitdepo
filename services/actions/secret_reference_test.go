// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"strings"
	"testing"
	"time"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/test"
	"forgejo.org/services/externalsecret"
	"forgejo.org/services/externalsecret/externalsecrettest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSecretReferences(t *testing.T) {
	defer unittest.OverrideFixtures("services/actions/TestGetSecretsOfJob")()
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	fake := externalsecrettest.New(t)
	fake.Set("db-password", "", "hunter2")

	const vault = "https://kv1.vault.azure.net"
	c := &secret_model.AzureConnection{Name: "prod", Cloud: "public", TenantID: "t", ClientID: "c", Vaults: []string{vault}}
	require.NoError(t, externalsecret.SaveConnection(ctx, c, "s3cret", false))
	g := &secret_model.ReferenceGrant{ConnectionID: c.ID, Vault: vault, SecretPattern: "db-*", OwnerID: 2}
	require.NoError(t, secret_model.InsertGrant(ctx, g))
	ref, err := secret_model.InsertSecretReference(ctx, 2, 0, 0, 0, "DB", &secret_model.Reference{
		Provider: secret_model.ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "db-password",
	})
	require.NoError(t, err)
	_, err = secret_model.InsertEncryptedSecret(ctx, 2, 0, 0, "secret_1", "the sky is blue")
	require.NoError(t, err)

	_, err = secret_model.InsertSecretReference(ctx, 2, 0, 0, 0, "DB_JSON", &secret_model.Reference{
		Provider: secret_model.ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "db-json",
	})
	require.NoError(t, err)
	fake.Set("db-json", "", `{"user":"alice"}`)

	// the fixture repository has no git data: the run's workflow file and branch state are set here
	blob, protected := "blob1", false
	defer test.MockVariableValue(&workflowStateOfRun, func(context.Context, *actions_model.ActionRun) (string, bool, error) {
		return blob, protected, nil
	})()
	// tick ticks secret for the workflow file of the fixture runs and a job without an ID (jobs 600 and 611)
	tick := func(t *testing.T, secretID int64) *secret_model.ReferenceTick {
		tk := &secret_model.ReferenceTick{RepoID: 63, WorkflowPath: ".forgejo/workflows/running.yaml", SecretID: secretID, TickedBlob: "blob1", TickedBy: 2}
		require.NoError(t, db.Insert(ctx, tk))
		return tk
	}

	t.Run("Fork pull request gets nothing", func(t *testing.T) {
		pctx, pending := secret_model.WithPendingReferences(ctx)
		secrets, err := getSecretsOfJob(pctx, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: 604}))
		require.NoError(t, err)
		assert.Empty(t, secrets)
		assert.False(t, pending.Found())
	})

	// taskOf returns a task of job 600 (a push run of repository 63, owned by user 2) with payload, after checking
	// that the pick transaction only notes the references, without a value
	taskOf := func(t *testing.T, payload string) *actions_model.ActionTask {
		job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: 600})
		require.NoError(t, job.LoadRun(ctx))
		require.NoError(t, job.Run.LoadRepo(ctx))
		require.EqualValues(t, 2, job.Run.Repo.OwnerID)
		job.WorkflowPayload = []byte(payload)
		pctx, pending := secret_model.WithPendingReferences(ctx)
		secrets, err := getSecretsOfJob(pctx, job)
		require.NoError(t, err)
		for _, v := range secrets {
			assert.NotEqual(t, "hunter2", v)
		}
		require.Equal(t, strings.Contains(payload, "secrets.DB") || strings.Contains(payload, "toJSON(secrets)"), pending.Found(),
			"only a reference the job reads is noted")
		return &actions_model.ActionTask{ID: 77, JobID: job.ID, Job: job}
	}
	resolutions := func(t *testing.T, result string) []*audit_model.Entry {
		var entries []*audit_model.Entry
		require.NoError(t, db.GetEngine(ctx).Where("action = ? AND result = ? AND target_id = ?", "activity.actions_secret.resolved", result, ref.ID).Find(&entries))
		return entries
	}
	withoutTokens := func(secrets map[string]string) map[string]string {
		delete(secrets, "GITHUB_TOKEN")
		delete(secrets, "GITEA_TOKEN")
		delete(secrets, "FORGEJO_TOKEN")
		return secrets
	}

	t.Run("A reference the job doesn't name is not resolved", func(t *testing.T) {
		// (the pick then needs no second pass: taskOf checks it notes nothing)
		secrets, msg := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.SECRET_1 }}\n"))
		assert.Empty(t, msg)
		assert.Equal(t, map[string]string{"SECRET_1": "the sky is blue"}, withoutTokens(secrets))
		assert.Empty(t, fake.Gets())
	})

	const readsDB = "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }} ${{ secrets.SECRET_1 }}\n"
	logOf := func(t *testing.T, task *actions_model.ActionTask) string {
		if task.LogLength == 0 {
			return ""
		}
		rows, err := actions_module.ReadLogs(ctx, false, task.LogFilename, 0, task.LogLength)
		require.NoError(t, err)
		var b strings.Builder
		for _, row := range rows {
			b.WriteString(row.Content + "\n")
		}
		return b.String()
	}

	t.Run("Without a tick the value is empty and the log says so without naming the secret", func(t *testing.T) {
		task := taskOf(t, readsDB)
		task.LogFilename = "not-released.log"
		secrets, msg := resolveSecretReferences(ctx, task)
		assert.Empty(t, msg)
		assert.Equal(t, map[string]string{"SECRET_1": "the sky is blue", "DB": ""}, withoutTokens(secrets))
		assert.Empty(t, fake.Gets(), "the store is not asked")
		log := logOf(t, task)
		assert.Contains(t, log, NotReleasedNotice)
		assert.NotContains(t, log, "DB")
		assert.NotContains(t, NotReleasedNotice, "DB")
		assert.Empty(t, resolutions(t, audit_model.ResultSuccess))
	})

	refTick := tick(t, ref.ID)

	t.Run("Release rule", func(t *testing.T) {
		get := func(t *testing.T, jobID int64) string {
			job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: jobID})
			require.NoError(t, job.LoadRun(ctx))
			require.NoError(t, job.Run.LoadRepo(ctx))
			job.WorkflowPayload = []byte(readsDB)
			task := &actions_model.ActionTask{ID: 80, JobID: job.ID, Job: job, LogFilename: "release-rule.log"}
			secrets, msg := resolveSecretReferences(ctx, task)
			require.Empty(t, msg)
			return secrets["DB"]
		}
		stored := func(t *testing.T) *secret_model.ReferenceTick {
			return unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceTick{ID: refTick.ID})
		}
		defer func() { blob, protected = "blob1", false }()

		assert.Equal(t, "hunter2", get(t, 600), "the ticked workflow file, outside a protected branch")
		assert.Empty(t, stored(t).ProtectedBlob)

		blob = "blob2"
		assert.Empty(t, get(t, 600), "an edited workflow file, outside a protected branch")

		protected = true
		assert.Equal(t, "hunter2", get(t, 600), "an edited workflow file on a protected branch")
		assert.Equal(t, "blob2", stored(t).ProtectedBlob, "and it is noted")
		assert.Equal(t, "blob1", stored(t).TickedBlob)

		protected = false
		assert.Equal(t, "hunter2", get(t, 600), "the file that reached a protected branch, outside one")
		blob = "blob1"
		assert.Equal(t, "hunter2", get(t, 600), "the ticked file still")
		blob = "blob3"
		assert.Empty(t, get(t, 600))
		blob = ""
		protected = true
		assert.Empty(t, get(t, 600), "a workflow file that can't be found")

		// jobs 602 and 604 are runs of a pull request from a fork (pull_request_target and pull_request)
		blob = "blob1"
		assert.Empty(t, get(t, 602), "a pull request from a fork, even on a protected branch with the ticked file")
		assert.Empty(t, get(t, 604))

		// a tick for another job of the same file doesn't count
		_, err := db.GetEngine(ctx).ID(refTick.ID).Cols("job_id").Update(&secret_model.ReferenceTick{JobID: "other"})
		require.NoError(t, err)
		assert.Empty(t, get(t, 600), "another job's tick")
		_, err = db.GetEngine(ctx).Exec("UPDATE secret_reference_tick SET job_id = '' WHERE id = ?", refTick.ID)
		require.NoError(t, err)
		assert.Equal(t, "hunter2", get(t, 600))
	})

	t.Run("Resolved", func(t *testing.T) {
		secrets, msg := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }} ${{ secrets.SECRET_1 }}\n"))
		assert.Empty(t, msg)
		assert.Equal(t, map[string]string{"SECRET_1": "the sky is blue", "DB": "hunter2"}, withoutTokens(secrets))
		entries := resolutions(t, audit_model.ResultSuccess)
		require.NotEmpty(t, entries)
		entries = entries[len(entries)-1:]
		assert.Contains(t, entries[0].Data, `"version":"0123456789abcdef0123456789abcdef"`)
		assert.Contains(t, entries[0].Data, `"task_id":77`)
		assert.NotContains(t, entries[0].Data, "hunter2")
	})

	t.Run("Dynamic access resolves every ticked reference", func(t *testing.T) {
		secrets, _ := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ toJSON(secrets) }}\n"))
		assert.Equal(t, "hunter2", secrets["DB"])
		assert.Empty(t, secrets["DB_JSON"], "not ticked")
		jsonRef := unittest.AssertExistsAndLoadBean(t, &secret_model.Secret{OwnerID: 2, Name: "DB_JSON"})
		tick(t, jsonRef.ID)
		secrets, msg := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ toJSON(secrets) }}\n"))
		assert.Empty(t, msg)
		assert.Equal(t, "hunter2", secrets["DB"])
		assert.JSONEq(t, `{"user":"alice"}`, secrets["DB_JSON"])
	})

	// job 610 is the inner job of a workflow call whose caller, job 611, maps the secrets: the mapping sees the values
	t.Run("A reusable workflow's mapping transforms the values", func(t *testing.T) {
		_, err := db.GetEngine(ctx).Exec("UPDATE action_run_job SET workflow_payload = ? WHERE id = 611", `"on":
  workflow_dispatch:
jobs:
  invoke-reusable:
    uses: ./.forgejo/workflows/produce-specific.yml
    secrets:
      upper: ${{ format('{0}!', secrets.db) }}
      user: ${{ fromJSON(secrets.db_json).user }}
      same: ${{ secrets.db == 'hunter2' }}
      plain: ${{ secrets.secret_1 }}
__metadata:
  workflow_call_id: b5a9f46f1f2513d7777fde50b169d323a6519e349cc175484c947ac315a209ed
`)
		require.NoError(t, err)
		job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: 610})
		pctx, pending := secret_model.WithPendingReferences(ctx)
		_, err = getSecretsOfJob(pctx, job)
		require.NoError(t, err)
		require.True(t, pending.Found(), "the caller's references are noted")

		secrets, msg := resolveSecretReferences(ctx, &actions_model.ActionTask{ID: 78, JobID: job.ID, Job: job})
		assert.Empty(t, msg)
		assert.Equal(t, map[string]string{"UPPER": "hunter2!", "USER": "alice", "SAME": "true", "PLAIN": "the sky is blue"}, withoutTokens(secrets))
	})

	// with secrets: inherit, the inner job's names decide: a reference it doesn't read is not resolved, even a failing one
	t.Run("An inherited reference the reusable workflow doesn't name is not resolved", func(t *testing.T) {
		broken, err := secret_model.InsertSecretReference(ctx, 2, 0, 0, 0, "BROKEN", &secret_model.Reference{
			Provider: secret_model.ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "db-missing",
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, secret_model.DeleteSecret(ctx, broken)) }()
		_, err = db.GetEngine(ctx).Exec("UPDATE action_run_job SET workflow_payload = ? WHERE id = 611", `"on":
  workflow_dispatch:
jobs:
  invoke-reusable:
    uses: ./.forgejo/workflows/produce-specific.yml
    secrets: inherit
__metadata:
  workflow_call_id: b5a9f46f1f2513d7777fde50b169d323a6519e349cc175484c947ac315a209ed
`)
		require.NoError(t, err)
		job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: 610})
		job.WorkflowPayload = []byte(strings.Replace(string(job.WorkflowPayload), `echo "OK!"`, "echo ${{ secrets.DB }}", 1))
		require.NoError(t, job.LoadRun(ctx))
		require.NoError(t, job.Run.LoadRepo(ctx))
		secrets, msg := resolveSecretReferences(ctx, &actions_model.ActionTask{ID: 79, JobID: job.ID, Job: job})
		assert.Empty(t, msg)
		assert.Equal(t, "hunter2", secrets["DB"])
		assert.NotContains(t, secrets, "BROKEN")
		assert.NotContains(t, secrets, "DB_JSON")
		for _, get := range fake.Gets() {
			assert.NotContains(t, get, "db-missing")
		}
	})

	t.Run("The references of a fetch request share a time budget", func(t *testing.T) {
		defer test.MockVariableValue(&ResolveBudget, 0)()
		_, msg := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }}\n"))
		assert.Equal(t, "The secret DB could not be read from Azure Key Vault: the store did not answer in time.", msg)

		// a request's deadline is set once: a later task of the same request gets what is left of it, not a new one
		rctx := WithResolveDeadline(ctx)
		ResolveBudget = time.Hour
		assert.True(t, ResolveDeadlinePassed(WithResolveDeadline(rctx)))
		_, msg = resolveSecretReferences(rctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }}\n"))
		assert.Equal(t, "The secret DB could not be read from Azure Key Vault: the store did not answer in time.", msg)
		assert.False(t, ResolveDeadlinePassed(WithResolveDeadline(ctx)))
	})

	t.Run("Revoked grant fails the job", func(t *testing.T) {
		require.NoError(t, secret_model.DeleteGrant(ctx, g.ID))
		secrets, msg := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }}\n"))
		assert.Nil(t, secrets)
		assert.Equal(t, "The secret DB could not be read from Azure Key Vault: no grant allows this reference here (it may have been revoked).", msg)
		entries := resolutions(t, audit_model.ResultFailure)
		require.NotEmpty(t, entries)
		assert.Contains(t, entries[len(entries)-1].Data, `"reason":"no_grant"`)
	})
}

// A task whose reference failed is stopped even when the runner gave up on the request (its context is cancelled).
func TestFailTaskForSecretAfterCancel(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	task := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
	require.Equal(t, actions_model.StatusRunning, task.Status)
	task.LogFilename, task.LogSize, task.LogLength, task.LogIndexes = "fail-after-cancel.log", 0, 0, nil // the fixture's log file doesn't exist
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, failTaskForSecret(ctx, task, "The secret DB could not be read from Azure Key Vault: the store did not answer in time."))
	task = unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
	assert.Equal(t, actions_model.StatusFailure, task.Status)
	assert.EqualValues(t, 1, task.LogLength)
}

// Only a person ticks: the Actions user and the identity of an organization, project or repository access token
// never do, whatever the reference.
func TestMayTickReference(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3}) // of org3; user2 is an owner, user4 is not
	own, org := &secret_model.Secret{ID: 1, RepoID: repo.ID}, &secret_model.Secret{ID: 2, OwnerID: repo.OwnerID}
	for _, tc := range []struct {
		name     string
		doer     *user_model.User
		own, org bool
	}{
		{"organization owner", unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2}), true, true},
		{"site admin", unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1}), true, true},
		{"repository admin", unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4}), true, false},
		{"Actions user", user_model.NewActionsUser(), false, false},
		{"access token identity", user_model.NewAccessTokenBot(&auth_model.AccessToken{ID: 7, OwnerType: auth_model.AccessTokenOwnerRepo, OwnerID: repo.ID}), false, false},
		{"nobody", nil, false, false},
	} {
		ok, err := MayTickReference(ctx, tc.doer, repo, own)
		require.NoError(t, err)
		assert.Equal(t, tc.own, ok, tc.name)
		ok, err = MayTickReference(ctx, tc.doer, repo, org)
		require.NoError(t, err)
		assert.Equal(t, tc.org, ok, tc.name)
	}
	// a reference of another owner is nobody's to tick here
	ok, err := MayTickReference(ctx, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1}), repo, &secret_model.Secret{ID: 3, OwnerID: 999})
	require.NoError(t, err)
	assert.False(t, ok)
}
