// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package backup

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"forgejo.org/models/db"

	"code.forgejo.org/xorm/xorm/contexts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sqlCounter struct {
	on atomic.Bool
	n  atomic.Int64
}

func (c *sqlCounter) BeforeProcess(ctx *contexts.ContextHook) (context.Context, error) {
	if c.on.Load() {
		c.n.Add(1)
	}
	return db.TracingHook{}.BeforeProcess(ctx)
}

func (c *sqlCounter) AfterProcess(ctx *contexts.ContextHook) error {
	return db.TracingHook{}.AfterProcess(ctx)
}

var (
	queryCounter     = &sqlCounter{}
	queryCounterOnce sync.Once
)

// countQueries runs fn and returns the number of statements it ran.
func countQueries(t *testing.T, fn func()) int64 {
	t.Helper()
	queryCounterOnce.Do(func() {
		x, err := db.GetMasterEngine(db.GetEngine(db.DefaultContext))
		require.NoError(t, err)
		x.AddHook(queryCounter)
	})
	queryCounter.n.Store(0)
	queryCounter.on.Store(true)
	defer queryCounter.on.Store(false)
	fn()
	return queryCounter.n.Load()
}

// A change that sends a scope's names back costs a lookup per name and one query for the entries in the trash,
// not a lookup per name and entry.
func TestPolicyUpdateQueries(t *testing.T) {
	ctx, _ := setup(t)
	repos := []string{"user2/repo1", "user2/repo2", "user5/repo4", "user2/repo15"}
	orgs := []string{"org3", "org6", "org7", "org17"}
	for n := 2; n <= 4; n++ {
		_, err := CreatePolicy(ctx, PolicyOptions{Name: fmt.Sprint("scope", n), Repos: repos[:n], Orgs: orgs[:n], Schedule: "@daily", Profile: "s3", Prefix: fmt.Sprint(n)})
		require.NoError(t, err)
	}
	_, err := db.GetEngine(ctx).Exec("UPDATE repository SET trashed_unix = 1 WHERE id = 1")
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).Exec(`UPDATE "user" SET trashed_unix = 1 WHERE id = 3`)
	require.NoError(t, err)

	var counts []int64
	for n := 2; n <= 4; n++ {
		opts := PolicyOptions{Name: fmt.Sprint("scope", n), Repos: repos[:n], Orgs: orgs[:n], Schedule: "@daily", Profile: "s3", Prefix: fmt.Sprint(n)}
		counts = append(counts, countQueries(t, func() {
			p, err := UpdatePolicy(ctx, opts.Name, opts)
			require.NoError(t, err)
			assert.Len(t, p.RepoIDs, n)
			assert.Len(t, p.OrgIDs, n)
		}))
	}
	assert.Equal(t, counts[1]-counts[0], counts[2]-counts[1], "the queries grow with the names, not with names × scope: %v", counts)
}
