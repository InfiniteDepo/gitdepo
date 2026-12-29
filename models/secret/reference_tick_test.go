// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package secret

import (
	"context"
	"testing"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/builder"
)

func TestReferenceTicks(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	const vault = "https://kv.vault.azure.net"
	c := &AzureConnection{Name: "prod", Cloud: "public", TenantID: "t", ClientID: "c", Vaults: []string{vault}}
	require.NoError(t, SaveAzureConnection(ctx, c, false))
	for _, g := range []*ReferenceGrant{{OwnerID: 2}, {OwnerID: 3}, {OwnerID: 2, RepoID: 1}} {
		g.ConnectionID, g.Vault, g.SecretPattern = c.ID, vault, "*"
		require.NoError(t, InsertGrant(ctx, g))
	}
	ref := func(typ string) *Reference {
		return &Reference{Provider: ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "db-password", Type: typ}
	}
	// repository 1 belongs to user 2, repository 3 to organization 3
	repo1 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	own, err := InsertSecretReference(ctx, 0, 0, 1, 0, "DB", ref(""))
	require.NoError(t, err)
	owner, err := InsertSecretReference(ctx, 2, 0, 0, 0, "OWNER_DB", ref(TypeText))
	require.NoError(t, err)
	assert.Empty(t, owner.Reference.Type, "text is stored as the default")
	other, err := InsertSecretReference(ctx, 3, 0, 0, 0, "ORG_DB", ref(""))
	require.NoError(t, err)
	_, err = InsertEncryptedSecret(ctx, 0, 0, 1, "PLAIN", "value")
	require.NoError(t, err)
	_, err = InsertSecretReference(ctx, 0, 0, 1, 0, "BAD", ref("certificate"))
	require.ErrorIs(t, err, ErrInvalidReference)

	refs, err := FindReferencesForRepo(ctx, repo1)
	require.NoError(t, err)
	require.Len(t, refs, 2, "its own and its owner's, never a stored value or another owner's")
	assert.Equal(t, []int64{own.ID, owner.ID}, []int64{refs[0].ID, refs[1].ID})

	tick, err := GetTick(ctx, 1, ".forgejo/workflows/ci.yml", "build", own.ID)
	require.NoError(t, err)
	assert.Nil(t, tick, "deny by default")

	require.NoError(t, Tick(ctx, repo1, own, ".forgejo/workflows/ci.yml", "build", 4))
	require.NoError(t, Tick(ctx, repo1, own, ".forgejo/workflows/ci.yml", "build", 2), "ticking again replaces the tick")
	require.NoError(t, Tick(ctx, repo1, owner, ".forgejo/workflows/ci.yml", "build", 2))
	tick, err = GetTick(ctx, 1, ".forgejo/workflows/ci.yml", "build", own.ID)
	require.NoError(t, err)
	require.NotNil(t, tick)
	assert.EqualValues(t, 2, tick.TickedBy)
	for _, miss := range []struct {
		repo      int64
		path, job string
		secret    int64
	}{{2, ".forgejo/workflows/ci.yml", "build", own.ID}, {1, ".forgejo/workflows/other.yml", "build", own.ID}, {1, ".forgejo/workflows/ci.yml", "deploy", own.ID}, {1, ".forgejo/workflows/ci.yml", "build", other.ID}} {
		got, err := GetTick(ctx, miss.repo, miss.path, miss.job, miss.secret)
		require.NoError(t, err)
		assert.Nil(t, got, "a tick is for one repository, workflow file, job and secret")
	}

	count := func(cond builder.Cond) int64 {
		n, err := db.GetEngine(ctx).Where(cond).Count(new(ReferenceTick))
		require.NoError(t, err)
		return n
	}
	audited := func(action string) int64 {
		n, err := db.GetEngine(ctx).Where("action = ? AND repo_id = 1", action).Count(new(audit_model.Entry))
		require.NoError(t, err)
		return n
	}
	assert.EqualValues(t, 3, audited("repo.actions_secret.ticked"))

	t.Run("An audit failure refuses the tick", func(t *testing.T) {
		defer test.MockVariableValue(&audit_model.InsertEntry, func(context.Context, *audit_model.Entry) error { return assert.AnError })()
		require.ErrorIs(t, Tick(ctx, repo1, own, ".forgejo/workflows/ci.yml", "deploy", 2), assert.AnError)
		require.ErrorIs(t, Untick(ctx, repo1, own, tick), assert.AnError)
	})
	assert.EqualValues(t, 2, count(builder.Eq{"repo_id": 1}), "neither happened")

	t.Run("A repository that moved keeps only what it still inherits", func(t *testing.T) {
		moved := *repo1
		moved.OwnerID = 3
		require.NoError(t, DropUninheritedTicks(ctx, &moved))
		assert.EqualValues(t, 1, count(builder.Eq{"repo_id": 1}))
		assert.EqualValues(t, 1, count(builder.Eq{"secret_id": own.ID}), "its own reference stays ticked")
	})

	t.Run("Untick", func(t *testing.T) {
		require.NoError(t, Untick(ctx, repo1, own, tick))
		assert.EqualValues(t, 0, count(builder.Eq{"repo_id": 1}))
		assert.EqualValues(t, 1, audited("repo.actions_secret.unticked"))
	})

	t.Run("Ticks go with their secret", func(t *testing.T) {
		require.NoError(t, Tick(ctx, repo1, own, ".forgejo/workflows/ci.yml", "build", 2))
		require.NoError(t, Tick(ctx, repo1, owner, ".forgejo/workflows/ci.yml", "build", 2))
		require.NoError(t, DeleteSecret(ctx, own))
		assert.EqualValues(t, 0, count(builder.Eq{"secret_id": own.ID}))

		// a value replaces the reference that was ticked
		owner.SetData("plain")
		require.NoError(t, UpdateSecret(ctx, owner, true, "data", "reference"))
		assert.EqualValues(t, 0, count(builder.Eq{"secret_id": owner.ID}))

		// secrets deleted in bulk, with their organization or project
		require.NoError(t, db.Insert(ctx, &ReferenceTick{RepoID: 3, WorkflowPath: "w", JobID: "j", SecretID: other.ID}))
		require.NoError(t, DeleteTicksWithoutSecret(ctx))
		assert.EqualValues(t, 1, count(builder.Eq{"secret_id": other.ID}))
		_, err := db.DeleteByID[Secret](ctx, other.ID)
		require.NoError(t, err)
		require.NoError(t, DeleteTicksWithoutSecret(ctx))
		assert.EqualValues(t, 0, count(builder.Eq{"secret_id": other.ID}))
	})
}

func TestReferenceTypes(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	const vault = "https://kv.vault.azure.net"
	c := &AzureConnection{Name: "prod", Cloud: "public", TenantID: "t", ClientID: "c", Vaults: []string{vault}}
	require.NoError(t, SaveAzureConnection(ctx, c, false))
	require.NoError(t, InsertGrant(ctx, &ReferenceGrant{ConnectionID: c.ID, Vault: vault, SecretPattern: "*", OwnerID: 2, RepoID: 1}))
	// a file or a key is delivered by download, which an environment's secrets are not: they can't be made there
	for _, typ := range []string{TypeSSHKey, TypeFile} {
		_, err := InsertSecretReference(ctx, 0, 0, 1, 5, "ENV_FILE", &Reference{Provider: ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "x", Type: typ})
		require.ErrorIs(t, err, ErrInvalidReference, typ)
	}
	unittest.AssertNotExistsBean(t, &Secret{Name: "ENV_FILE"})
	for name, typ := range map[string]string{"LOGIN": TypeUsernamePassword, "DEPLOY_KEY": TypeSSHKey, "CERT": TypeFile} {
		_, err := InsertSecretReference(ctx, 0, 0, 1, 0, name, &Reference{Provider: ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "x", Type: typ})
		require.NoError(t, err)
	}
	value := `{"username":"svc","password":"hunter2"}`
	var asked []string
	rctx := WithResolver(ctx, func(_ context.Context, sec *Secret) (string, error) {
		asked = append(asked, sec.Name)
		return value, nil
	})

	secrets, err := FetchActionSecrets(WithReferencedNames(rctx, nil, true), 2, 0, 1)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"LOGIN_USERNAME": "svc", "LOGIN_PASSWORD": "hunter2"}, secrets, "a file or a key is never in the secrets of a job")
	assert.Equal(t, []string{"LOGIN"}, asked)

	secrets, err = FetchActionSecrets(WithReferencedNames(rctx, []string{"LOGIN_PASSWORD"}, false), 2, 0, 1)
	require.NoError(t, err)
	assert.Len(t, secrets, 2, "naming either half reads it")
	secrets, err = FetchActionSecrets(WithReferencedNames(rctx, []string{"LOGIN", "CERT", "DEPLOY_KEY"}, false), 2, 0, 1)
	require.NoError(t, err)
	assert.Empty(t, secrets)

	// not released to the job: both empty
	value = ""
	secrets, err = FetchActionSecrets(WithReferencedNames(rctx, nil, true), 2, 0, 1)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"LOGIN_USERNAME": "", "LOGIN_PASSWORD": ""}, secrets)

	value = "not json: hunter2"
	_, err = FetchActionSecrets(WithReferencedNames(rctx, nil, true), 2, 0, 1)
	require.ErrorIs(t, err, ErrInvalidUsernamePassword)
	assert.NotContains(t, err.Error(), "hunter2")

	pctx, pending := WithPendingReferences(ctx)
	secrets, err = FetchActionSecrets(pctx, 2, 0, 1)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"LOGIN_USERNAME": "", "LOGIN_PASSWORD": ""}, secrets)
	assert.True(t, pending.Found())
}
