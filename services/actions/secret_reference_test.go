// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"testing"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unittest"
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

	pctx, pending := secret_model.WithPendingReferences(ctx)

	t.Run("Fork pull request gets nothing", func(t *testing.T) {
		secrets, err := getSecretsOfJob(pctx, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: 604}))
		require.NoError(t, err)
		assert.Empty(t, secrets)
	})

	taskOf := func(t *testing.T, payload string) (*actions_model.ActionTask, map[string]string) {
		job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: 600})
		require.NoError(t, job.LoadRun(ctx))
		require.NoError(t, job.Run.LoadRepo(ctx))
		require.EqualValues(t, 2, job.Run.Repo.OwnerID)
		job.WorkflowPayload = []byte(payload)
		secrets, err := getSecretsOfJob(pctx, job)
		require.NoError(t, err)
		require.Len(t, pending.In(secrets["DB"]), 1)
		return &actions_model.ActionTask{ID: 77, JobID: job.ID, Job: job}, secrets
	}
	resolutions := func(t *testing.T, result string) []*audit_model.Entry {
		var entries []*audit_model.Entry
		require.NoError(t, db.GetEngine(ctx).Where("action = ? AND result = ? AND target_id = ?", "activity.actions_secret.resolved", result, ref.ID).Find(&entries))
		return entries
	}

	t.Run("A reference the job doesn't name is not resolved", func(t *testing.T) {
		task, secrets := taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.SECRET_1 }}\n")
		assert.Empty(t, resolveSecretReferences(ctx, task, secrets, pending))
		assert.Equal(t, map[string]string{"SECRET_1": "the sky is blue"}, secrets)
		assert.Empty(t, fake.Gets())
	})

	t.Run("Resolved", func(t *testing.T) {
		task, secrets := taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }} ${{ secrets.SECRET_1 }}\n")
		assert.Empty(t, resolveSecretReferences(ctx, task, secrets, pending))
		assert.Equal(t, map[string]string{"SECRET_1": "the sky is blue", "DB": "hunter2"}, secrets)
		entries := resolutions(t, audit_model.ResultSuccess)
		require.Len(t, entries, 1)
		assert.Contains(t, entries[0].Data, `"version":"0123456789abcdef0123456789abcdef"`)
		assert.Contains(t, entries[0].Data, `"task_id":77`)
		assert.NotContains(t, entries[0].Data, "hunter2")
	})

	t.Run("Dynamic access resolves every reference", func(t *testing.T) {
		task, secrets := taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ toJSON(secrets) }}\n")
		assert.Empty(t, resolveSecretReferences(ctx, task, secrets, pending))
		assert.Equal(t, "hunter2", secrets["DB"])
	})

	t.Run("Revoked grant fails the job", func(t *testing.T) {
		require.NoError(t, secret_model.DeleteGrant(ctx, g.ID))
		task, secrets := taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }}\n")
		msg := resolveSecretReferences(ctx, task, secrets, pending)
		assert.Equal(t, "The secret DB could not be read from Azure Key Vault: no grant allows this reference here (it may have been revoked).", msg)
		entries := resolutions(t, audit_model.ResultFailure)
		require.Len(t, entries, 1)
		assert.Contains(t, entries[0].Data, `"reason":"no_grant"`)
	})
}
