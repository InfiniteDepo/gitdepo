// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package externalsecret_test

import (
	"strings"
	"testing"

	secret_model "forgejo.org/models/secret"
	"forgejo.org/modules/test"
	"forgejo.org/services/externalsecret"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTenantValidation(t *testing.T) {
	for _, id := range []string{"tenant-1", "72f988bf-86f1-41af-91ab-2d7cd011db47", "contoso.onmicrosoft.com"} {
		assert.True(t, externalsecret.ValidTenantID(id), id)
	}
	for _, id := range []string{"", ".", "..", "a/b", "../x", "a b", "tenant?x=1", "tenant#", "tenant_1", strings.Repeat("a", 65)} {
		assert.False(t, externalsecret.ValidTenantID(id), id)
		c := &secret_model.AzureConnection{Name: "prod", Cloud: "public", TenantID: id, ClientID: "client-1", Vaults: []string{vault}}
		require.ErrorIs(t, externalsecret.ValidateConnection(c), externalsecret.ErrInvalidConnection, id)
	}

	// a row from before the check never signs in
	fake, c, _, s := setup(t)
	c.TenantID = ".."
	require.NoError(t, secret_model.SaveAzureConnection(t.Context(), c, false))
	_, err := externalsecret.NewSession().Resolve(t.Context(), s)
	requireReason(t, err, externalsecret.ReasonSignIn)
	assert.Empty(t, fake.SignIns())
}

func TestPerOwnerCap(t *testing.T) {
	fake, _, _, s := setup(t) // a secret of repository 1, of user 2
	fake.Set("db-password", "", "hunter2")
	defer test.MockVariableValue(&externalsecret.MaxConcurrentPerOwner, 1)()

	release, ok := externalsecret.AcquireOwner(2)
	require.True(t, ok)
	_, ok = externalsecret.AcquireOwner(2)
	require.False(t, ok, "the owner's slots are used up")

	_, err := externalsecret.NewSession().Resolve(t.Context(), s)
	requireReason(t, err, externalsecret.ReasonBusy)
	assert.True(t, externalsecret.Retryable(err))
	assert.Empty(t, fake.Gets(), "the store is not asked")

	// another owner is not held up
	other, ok := externalsecret.AcquireOwner(3)
	require.True(t, ok)
	other()

	release()
	r, err := externalsecret.NewSession().Resolve(t.Context(), s)
	require.NoError(t, err)
	assert.Equal(t, "hunter2", r.Value)
	// the slot of the finished resolution is free again
	release, ok = externalsecret.AcquireOwner(2)
	require.True(t, ok)
	release()

	assert.False(t, externalsecret.Retryable(nil))
	_, err = externalsecret.NewSession().Resolve(t.Context(), &secret_model.Secret{})
	assert.False(t, externalsecret.Retryable(err))
}

func TestUsernamePasswordValue(t *testing.T) {
	fake, _, _, s := setup(t)
	s.Reference.Type = secret_model.TypeUsernamePassword

	fake.Set("db-password", "", `{"username":"svc","password":"hunter2"}`)
	r, err := externalsecret.NewSession().Resolve(t.Context(), s)
	require.NoError(t, err)
	u, p, err := secret_model.SplitUsernamePassword(r.Value)
	require.NoError(t, err)
	assert.Equal(t, "svc", u)
	assert.Equal(t, "hunter2", p)

	for _, value := range []string{"not-json-hunter2", `{"username":"only-hunter2"}`, `["hunter2"]`, `{"username":1,"password":"hunter2"}`} {
		fake.Set("db-password", "", value)
		_, err := externalsecret.NewSession().Resolve(t.Context(), s)
		requireReason(t, err, externalsecret.ReasonValue)
		assert.NotContains(t, err.Error(), "hunter2", "never the value")
		_, _, err = secret_model.SplitUsernamePassword(value)
		require.ErrorIs(t, err, secret_model.ErrInvalidUsernamePassword)
		assert.NotContains(t, err.Error(), "hunter2")
	}
}
