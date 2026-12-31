// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package externalsecret_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"forgejo.org/models/db"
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
	ctx := t.Context()

	t.Run("more jobs than slots wait for a slot and all get the value", func(t *testing.T) {
		defer test.MockVariableValue(&externalsecret.MaxConcurrentPerOwner, 2)()
		fake.SetDelay(100 * time.Millisecond)
		defer fake.SetDelay(0)
		errs := make(chan error, 6)
		for range cap(errs) {
			go func() {
				session := externalsecret.NewSession()
				session.Deadline = time.Now().Add(20 * time.Second)
				r, err := session.Resolve(ctx, s)
				if err == nil && r.Value != "hunter2" {
					err = assert.AnError
				}
				errs <- err
			}()
		}
		for range cap(errs) {
			require.NoError(t, <-errs)
		}
		assert.LessOrEqual(t, fake.MaxConcurrentGets(), 2, "never more lookups of the owner at once than its slots")
		assert.Len(t, fake.Gets(), cap(errs))
	})

	t.Run("a store that was asked and didn't answer in time was asked", func(t *testing.T) {
		defer test.MockVariableValue(&externalsecret.RequestTimeout, 20*time.Millisecond)()
		fake.SetDelay(200 * time.Millisecond)
		defer fake.SetDelay(0)
		_, err := externalsecret.NewSession().Resolve(ctx, s)
		requireReason(t, err, externalsecret.ReasonTimeout)
		assert.True(t, externalsecret.Retryable(err))
		assert.False(t, externalsecret.NotAsked(err))
		assert.False(t, externalsecret.NotAsked(nil))
		assert.False(t, externalsecret.NotAsked(assert.AnError))
	})

	defer test.MockVariableValue(&externalsecret.MaxConcurrentPerOwner, 1)()
	gets := len(fake.Gets())
	release, ok := externalsecret.AcquireOwner(ctx, 2)
	require.True(t, ok)

	t.Run("a job that waits past its deadline fails and can be run again", func(t *testing.T) {
		session := externalsecret.NewSession()
		session.Deadline = time.Now().Add(50 * time.Millisecond)
		_, err := session.Resolve(ctx, s)
		requireReason(t, err, externalsecret.ReasonBusy)
		assert.True(t, externalsecret.Retryable(err))
		assert.True(t, externalsecret.NotAsked(err))
		assert.Contains(t, err.Error(), "run the job again")

		// a request that ends while it waits was not held up by the owner's other jobs: it is not "busy"
		cctx, cancel := context.WithCancel(ctx)
		time.AfterFunc(20*time.Millisecond, cancel)
		_, err = externalsecret.NewSession().Resolve(cctx, s)
		requireReason(t, err, externalsecret.ReasonCancelled)
		assert.True(t, externalsecret.Retryable(err))
		assert.True(t, externalsecret.NotAsked(err))
		assert.NotContains(t, err.Error(), "too many")
		dctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		_, err = externalsecret.NewSession().Resolve(dctx, s)
		requireReason(t, err, externalsecret.ReasonTimeout)
		assert.True(t, externalsecret.NotAsked(err), "it timed out before the store was asked")

		// and a request that is given up stops waiting
		cctx, cancel = context.WithCancel(ctx)
		cancel()
		_, ok := externalsecret.AcquireOwner(cctx, 2)
		assert.False(t, ok)
		assert.Len(t, fake.Gets(), gets, "the store is not asked")
	})

	// another owner is not held up
	other, ok := externalsecret.AcquireOwner(ctx, 3)
	require.True(t, ok)
	other()

	// a waiting job goes on as soon as a slot is free
	done := make(chan error, 1)
	go func() {
		_, err := externalsecret.NewSession().Resolve(ctx, s)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	assert.Len(t, fake.Gets(), gets)
	release()
	require.NoError(t, <-done)
	// the slot of the finished resolution is free again
	release, ok = externalsecret.AcquireOwner(ctx, 2)
	require.True(t, ok)
	release()

	assert.False(t, externalsecret.Retryable(nil))
	_, err := externalsecret.NewSession().Resolve(ctx, &secret_model.Secret{})
	assert.False(t, externalsecret.Retryable(err))
}

// A reference of a repository made before grants were told apart by level, whose only grant is its owner's or its
// project's, is no longer read.
func TestRepositoryReferenceNeedsRepositoryGrant(t *testing.T) {
	fake, _, g, s := setup(t)
	fake.Set("db-password", "", "hunter2")
	_, err := externalsecret.NewSession().Resolve(t.Context(), s)
	require.NoError(t, err)
	gets := len(fake.Gets())

	for _, level := range []string{"repo_id = 0", "repo_id = 0, group_id = 7"} {
		_, err = db.GetEngine(t.Context()).Exec("UPDATE secret_reference_grant SET "+level+" WHERE id = ?", g.ID)
		require.NoError(t, err)
		_, err = externalsecret.NewSession().Resolve(t.Context(), s)
		requireReason(t, err, externalsecret.ReasonNoGrant)
	}
	assert.Len(t, fake.Gets(), gets, "the store is not asked")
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
