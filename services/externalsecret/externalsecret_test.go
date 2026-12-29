// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package externalsecret_test

import (
	"net/http"
	"strings"
	"testing"

	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/test"
	"forgejo.org/services/externalsecret"
	"forgejo.org/services/externalsecret/externalsecrettest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeVault(t *testing.T) {
	for in, want := range map[string]string{
		"https://My-Vault.vault.azure.net/": "https://my-vault.vault.azure.net",
		"https://kv1.vault.azure.net":       "https://kv1.vault.azure.net",
	} {
		got, err := externalsecret.NormalizeVault("public", in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got)
	}
	got, err := externalsecret.NormalizeVault("china", "https://kv1.vault.azure.cn")
	require.NoError(t, err)
	assert.Equal(t, "https://kv1.vault.azure.cn", got)
	for _, in := range []string{
		"http://kv1.vault.azure.net", "https://kv1.vault.azure.net:8443", "https://kv1.vault.azure.net/secrets",
		"https://user@kv1.vault.azure.net", "https://kv1.vault.azure.net?x=1", "https://kv1.vault.azure.net.evil.example",
		"https://evil.example", "https://a.b.vault.azure.net", "https://kv1.vault.azure.cn", "https://x.vault.azure.net",
	} {
		_, err := externalsecret.NormalizeVault("public", in)
		require.Error(t, err, in)
	}
	_, err = externalsecret.NormalizeVault("mars", "https://kv1.vault.azure.net")
	require.Error(t, err)
}

func TestParseScope(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	s, err := externalsecret.ParseScope(t.Context(), "user2")
	require.NoError(t, err)
	assert.Equal(t, secret_model.Scope{OwnerID: 2}, s)
	s, err = externalsecret.ParseScope(t.Context(), "user2/repo1")
	require.NoError(t, err)
	assert.Equal(t, secret_model.Scope{OwnerID: 2, RepoID: 1}, s)
	_, err = externalsecret.ParseScope(t.Context(), "user2/no-such-thing")
	require.ErrorIs(t, err, externalsecret.ErrUnknownScope)
	_, err = externalsecret.ParseScope(t.Context(), "no-such-user")
	require.ErrorIs(t, err, externalsecret.ErrUnknownScope)
}

const vault = "https://kv1.vault.azure.net"

// setup makes a connection with a client secret, a grant of db-* for user 2 and a secret of repository 1 (of user 2)
// that refers to db-password.
func setup(t *testing.T) (*externalsecrettest.Fake, *secret_model.AzureConnection, *secret_model.ReferenceGrant, *secret_model.Secret) {
	require.NoError(t, unittest.PrepareTestDatabase())
	fake := externalsecrettest.New(t)
	c := &secret_model.AzureConnection{Name: "prod", Cloud: "public", TenantID: "tenant-1", ClientID: "client-1", Vaults: []string{"https://KV1.vault.azure.net/"}}
	require.NoError(t, externalsecret.SaveConnection(t.Context(), c, "s3cret", false))
	assert.Equal(t, []string{vault}, c.Vaults)
	assert.NotContains(t, c.ClientSecret, "s3cret")
	g := &secret_model.ReferenceGrant{ConnectionID: c.ID, Vault: vault, SecretPattern: "db-*", OwnerID: 2, RepoID: 1}
	require.NoError(t, secret_model.InsertGrant(t.Context(), g))
	s, err := secret_model.InsertSecretReference(t.Context(), 0, 0, 1, 0, "DB", &secret_model.Reference{
		Provider: secret_model.ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "db-password",
	})
	require.NoError(t, err)
	return fake, c, g, s
}

func requireReason(t *testing.T, err error, reason string) {
	t.Helper()
	require.Error(t, err)
	assert.Equal(t, reason, externalsecret.Reason(err))
	assert.NotContains(t, err.Error(), externalsecrettest.VaultErrorText)
}

func TestResolve(t *testing.T) {
	fake, c, g, s := setup(t)
	ctx := t.Context()

	fake.Set("db-password", "", "hunter2")
	session := externalsecret.NewSession()
	r, err := session.Resolve(ctx, s)
	require.NoError(t, err)
	assert.Equal(t, "hunter2", r.Value)
	assert.Equal(t, "0123456789abcdef0123456789abcdef", r.Version)
	signIns := fake.SignIns()
	require.Len(t, signIns, 1)
	assert.Equal(t, "s3cret", signIns[0].Get("client_secret"))
	assert.Equal(t, "client-1", signIns[0].Get("client_id"))
	assert.Equal(t, "https://vault.azure.net/.default", signIns[0].Get("scope"))

	// one sign-in and one read per reference in a session
	_, err = session.Resolve(ctx, s)
	require.NoError(t, err)
	assert.Len(t, fake.SignIns(), 1)
	assert.Equal(t, []string{"db-password"}, fake.Gets())

	t.Run("Version", func(t *testing.T) {
		fake.Set("db-password", "fedcba9876543210fedcba9876543210", "old")
		v := *s
		ref := *s.Reference
		ref.Version = "fedcba9876543210fedcba9876543210"
		v.Reference = &ref
		r, err := externalsecret.NewSession().Resolve(ctx, &v)
		require.NoError(t, err)
		assert.Equal(t, "old", r.Value)
		assert.Equal(t, ref.Version, r.Version)
	})

	t.Run("Errors", func(t *testing.T) {
		missing := *s
		ref := *s.Reference
		ref.Name = "db-missing"
		missing.Reference = &ref
		_, err := externalsecret.NewSession().Resolve(ctx, &missing)
		requireReason(t, err, externalsecret.ReasonNotFound)

		for status, reason := range map[int]string{
			http.StatusForbidden:           externalsecret.ReasonForbidden,
			http.StatusInternalServerError: externalsecret.ReasonError,
			http.StatusFound:               externalsecret.ReasonError,
		} {
			fake.SetStatus(status)
			before := len(fake.Gets())
			_, err := externalsecret.NewSession().Resolve(ctx, s)
			requireReason(t, err, reason)
			assert.Len(t, fake.Gets(), before+1, "no redirect is followed")
		}
		fake.SetStatus(0)

		fake.Set("db-password", "", strings.Repeat("x", secret_model.MaxValueSize+1))
		_, err = externalsecret.NewSession().Resolve(ctx, s)
		requireReason(t, err, externalsecret.ReasonTooLarge)
		fake.Set("db-password", "", "hunter2")

		wrong := *c
		require.NoError(t, externalsecret.SaveConnection(ctx, &wrong, "wrong", false))
		_, err = externalsecret.NewSession().Resolve(ctx, s)
		requireReason(t, err, externalsecret.ReasonSignIn)
		require.NoError(t, externalsecret.SaveConnection(ctx, &wrong, "s3cret", false))
	})

	t.Run("Vault no longer listed", func(t *testing.T) {
		other := *c
		other.Vaults = []string{"https://kv2.vault.azure.net"}
		require.NoError(t, externalsecret.SaveConnection(ctx, &other, "", false))
		_, err := externalsecret.NewSession().Resolve(ctx, s)
		requireReason(t, err, externalsecret.ReasonConnection)
		require.NoError(t, externalsecret.SaveConnection(ctx, c, "", false))
	})

	t.Run("Revoked grant", func(t *testing.T) {
		before := len(fake.Gets())
		require.NoError(t, secret_model.DeleteGrant(ctx, g.ID))
		_, err := externalsecret.NewSession().Resolve(ctx, s)
		requireReason(t, err, externalsecret.ReasonNoGrant)
		assert.Len(t, fake.Gets(), before, "nothing is read without a grant")
	})
}

func TestResolveFederation(t *testing.T) {
	fake, c, _, s := setup(t)
	fake.Set("db-password", "", "hunter2")
	var claims map[string]any
	defer test.MockVariableValue(&externalsecret.SignAssertion, func(c map[string]any) (string, error) {
		claims = c
		return "signed-assertion", nil
	})()
	require.NoError(t, externalsecret.SaveConnection(t.Context(), c, "", true))
	assert.Empty(t, c.ClientSecret)

	r, err := externalsecret.NewSession().Resolve(t.Context(), s)
	require.NoError(t, err)
	assert.Equal(t, "hunter2", r.Value)
	form := fake.SignIns()[0]
	assert.Empty(t, form.Get("client_secret"))
	assert.Equal(t, "signed-assertion", form.Get("client_assertion"))
	assert.Equal(t, "urn:ietf:params:oauth:client-assertion-type:jwt-bearer", form.Get("client_assertion_type"))
	assert.Equal(t, externalsecret.FederationSubject(c.ID), claims["sub"])
	assert.Equal(t, "api://AzureADTokenExchange", claims["aud"])
	assert.Equal(t, externalsecret.FederationIssuer(), claims["iss"])
	assert.False(t, strings.HasPrefix(externalsecret.FederationSubject(c.ID), "repo:"), "no job's ID token has this subject")
}

func TestTestConnection(t *testing.T) {
	fake, c, _, _ := setup(t)
	result, err := externalsecret.TestConnection(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{vault: ""}, result, "a missing secret means the vault answers")
	fake.SetStatus(http.StatusForbidden)
	result, err = externalsecret.TestConnection(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{vault: externalsecret.ReasonForbidden}, result)
}
