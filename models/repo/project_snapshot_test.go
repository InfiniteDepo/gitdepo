// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo_test

import (
	"testing"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectSnapshotLineageCap(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	// 1000 ← 1001 ← … ← 1099 ← 1100: longer than a walk follows
	for id := int64(1001); id <= 1100; id++ {
		require.NoError(t, repo_model.InsertProjectSnapshotLineage(ctx, id, id-1, 1))
	}
	short, err := repo_model.ProjectSnapshotSources(ctx, 1050)
	require.NoError(t, err)
	assert.Len(t, short, 51)

	_, err = repo_model.ProjectSnapshotSources(ctx, 1100)
	require.ErrorContains(t, err, "restore lineage longer than", "never a partial list")
	_, err = repo_model.ProjectSnapshotDescendants(ctx, 1000)
	require.ErrorContains(t, err, "restored from it", "never a partial list")
	desc, err := repo_model.ProjectSnapshotDescendants(ctx, 1050)
	require.NoError(t, err)
	assert.Len(t, desc, 51)
}
