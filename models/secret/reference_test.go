// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package secret

import (
	"context"
	"testing"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/models/unittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrantCovers(t *testing.T) {
	org := &ReferenceGrant{OwnerID: 3}
	project := &ReferenceGrant{OwnerID: 3, GroupID: 7}
	repo := &ReferenceGrant{OwnerID: 3, GroupID: 7, RepoID: 5}
	for _, c := range []struct {
		name                string
		scope               Scope
		org, project, repo1 bool
	}{
		{"organization secret", Scope{OwnerID: 3}, true, false, false},
		{"project secret", Scope{OwnerID: 3, GroupID: 7}, true, true, false},
		{"other project", Scope{OwnerID: 3, GroupID: 8}, true, false, false},
		{"repository in the project", Scope{OwnerID: 3, GroupID: 7, RepoID: 5}, true, true, true},
		{"repository at the root", Scope{OwnerID: 3, RepoID: 6}, true, false, false},
		{"other owner", Scope{OwnerID: 4, GroupID: 7, RepoID: 9}, false, false, false},
		{"same repository moved to another owner", Scope{OwnerID: 4, GroupID: 7, RepoID: 5}, false, false, false},
		{"same repository moved out of the project", Scope{OwnerID: 3, RepoID: 5}, true, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.org, org.Covers(c.scope))
			assert.Equal(t, c.project, project.Covers(c.scope))
			assert.Equal(t, c.repo1, repo.Covers(c.scope))
		})
	}
	assert.False(t, (&ReferenceGrant{}).Covers(Scope{}), "a grant without a scope covers nothing")
}

func TestGrantMatches(t *testing.T) {
	g := &ReferenceGrant{Vault: "https://kv.vault.azure.net", SecretPattern: "payments-*"}
	assert.True(t, g.Matches("https://kv.vault.azure.net", "payments-db"))
	assert.True(t, g.Matches("https://kv.vault.azure.net", "PAYMENTS-DB"), "Key Vault names are case-insensitive")
	assert.False(t, g.Matches("https://kv.vault.azure.net", "billing-db"))
	assert.False(t, g.Matches("https://other.vault.azure.net", "payments-db"))
	assert.False(t, g.Matches("https://kv.vault.azure.net", "payments-a/b"), "not a Key Vault name")
	exact := &ReferenceGrant{Vault: "https://kv.vault.azure.net", SecretPattern: "db"}
	assert.True(t, exact.Matches("https://kv.vault.azure.net", "db"))
	assert.False(t, exact.Matches("https://kv.vault.azure.net", "db2"))
}

func TestInsertSecretReference(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	c := &AzureConnection{Name: "prod", Cloud: "public", TenantID: "t", ClientID: "c", Vaults: []string{"https://kv.vault.azure.net"}}
	require.NoError(t, SaveAzureConnection(ctx, c, false))
	ref := &Reference{Provider: ProviderAzureKeyVault, ConnectionID: c.ID, Vault: "https://kv.vault.azure.net", Name: "db-password"}

	// repository 1 belongs to user 2
	_, err := InsertSecretReference(ctx, 0, 0, 1, 0, "DB", ref)
	require.ErrorIs(t, err, ErrNoGrant)

	g := &ReferenceGrant{ConnectionID: c.ID, Vault: ref.Vault, SecretPattern: "db-*", OwnerID: 2}
	require.NoError(t, InsertGrant(ctx, g))
	_, err = InsertSecretReference(ctx, 0, 0, 1, 0, "DB", &Reference{Provider: ProviderAzureKeyVault, ConnectionID: c.ID, Vault: ref.Vault, Name: "db-password", Version: "../x"})
	require.ErrorIs(t, err, ErrInvalidReference)
	_, err = InsertSecretReference(ctx, 0, 0, 1, 0, "DB", &Reference{Provider: ProviderAzureKeyVault, ConnectionID: c.ID, Vault: ref.Vault, Name: "api-key"})
	require.ErrorIs(t, err, ErrNoGrant, "the pattern doesn't match")
	_, err = InsertSecretReference(ctx, 3, 0, 0, 0, "DB", ref)
	require.ErrorIs(t, err, ErrNoGrant, "another owner")

	s, err := InsertSecretReference(ctx, 0, 0, 1, 0, "db", ref)
	require.NoError(t, err)
	stored := unittest.AssertExistsAndLoadBean(t, &Secret{ID: s.ID})
	assert.Equal(t, ref, stored.Reference)
	assert.Empty(t, stored.Data)
	n, err := db.GetEngine(ctx).Where("action = ? AND target_id = ?", "repo.actions_secret.created", s.ID).Count(new(audit_model.Entry))
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)

	t.Run("Fetch", func(t *testing.T) {
		_, err := FetchActionSecrets(ctx, 2, 0, 1)
		require.ErrorIs(t, err, ErrInvalidReference, "a reference is never fetched outside a task")

		pctx, pending := WithPendingReferences(ctx)
		secrets, err := FetchActionSecrets(pctx, 2, 0, 1)
		require.NoError(t, err)
		assert.Empty(t, secrets["DB"], "no value in the pick transaction")
		assert.True(t, pending.Found())

		rctx := WithResolver(ctx, func(_ context.Context, sec *Secret) (string, error) {
			assert.Equal(t, s.ID, sec.ID)
			return "hunter2", nil
		})
		secrets, err = FetchActionSecrets(rctx, 2, 0, 1)
		require.NoError(t, err)
		assert.Equal(t, "hunter2", secrets["DB"])

		secrets, err = FetchActionSecrets(WithReferencedNames(rctx, []string{"OTHER"}, false), 2, 0, 1)
		require.NoError(t, err)
		assert.NotContains(t, secrets, "DB", "a reference the job doesn't name is left out")
		secrets, err = FetchActionSecrets(WithReferencedNames(rctx, nil, true), 2, 0, 1)
		require.NoError(t, err)
		assert.Equal(t, "hunter2", secrets["DB"])
	})

	t.Run("A value replaces the reference", func(t *testing.T) {
		stored.SetData("plain")
		require.NoError(t, UpdateSecret(ctx, stored, true, "data", "reference"))
		got := unittest.AssertExistsAndLoadBean(t, &Secret{ID: s.ID})
		assert.Nil(t, got.Reference)
		v, err := got.GetDecryptedData()
		require.NoError(t, err)
		assert.Equal(t, "plain", v)
	})

	t.Run("Revoked grant", func(t *testing.T) {
		require.NoError(t, DeleteGrant(ctx, g.ID))
		require.ErrorIs(t, CheckGrant(ctx, Scope{OwnerID: 2, RepoID: 1}, ref), ErrNoGrant)
	})
}
