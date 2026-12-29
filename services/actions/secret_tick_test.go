// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"

	"code.forgejo.org/xorm/xorm/contexts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type tickQueryCounter struct {
	on atomic.Bool
	n  atomic.Int64
}

func (c *tickQueryCounter) BeforeProcess(ctx *contexts.ContextHook) (context.Context, error) {
	if c.on.Load() {
		c.n.Add(1)
	}
	return db.TracingHook{}.BeforeProcess(ctx)
}

func (c *tickQueryCounter) AfterProcess(ctx *contexts.ContextHook) error {
	return db.TracingHook{}.AfterProcess(ctx)
}

// The "Key Vault access" table decides once who may tick the references of the organization, not once per reference.
func TestLoadTickTableQueryCount(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3}) // of org3
	repo.IsEmpty = true                                                        // the jobs are not the point: no git
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})      // an owner of org3, no site admin
	require.False(t, owner.IsAdmin)

	counter := &tickQueryCounter{}
	x, err := db.GetMasterEngine(db.GetEngine(db.DefaultContext))
	require.NoError(t, err)
	x.AddHook(counter)

	n := 0
	add := func(count int) {
		for range count {
			n++
			require.NoError(t, db.Insert(ctx, &secret_model.Secret{OwnerID: repo.OwnerID, Name: fmt.Sprintf("REF_%d", n), Reference: &secret_model.Reference{
				Provider: secret_model.ProviderAzureKeyVault, Vault: "https://kv1.vault.azure.net", Name: "db-password",
			}}))
		}
	}
	// load returns how many queries the table takes: read until two readings agree, as a stray query of another
	// goroutine can land in one
	load := func() int64 {
		var last int64 = -1
		for range 10 {
			counter.n.Store(0)
			counter.on.Store(true)
			table, err := LoadTickTable(ctx, owner, repo)
			counter.on.Store(false)
			require.NoError(t, err)
			require.Len(t, table.Secrets, n)
			got := counter.n.Load()
			if got == last {
				return got
			}
			last = got
		}
		require.Fail(t, "the query count never settled")
		return 0
	}

	add(1)
	one := load()
	add(5)
	assert.Equal(t, one, load(), "six references of the organization take the queries of one")
}
