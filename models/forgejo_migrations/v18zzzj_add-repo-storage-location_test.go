// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_addRepoStorageLocation(t *testing.T) {
	type Repository struct {
		ID        int64
		OwnerName string
		LowerName string
		Name      string
		GroupID   int64
		GroupName string
	}
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(Repository))
	defer deferable()
	require.NotNil(t, x)
	for _, r := range []*Repository{
		{OwnerName: "User2", LowerName: "repo1", Name: "Repo1"},
		{OwnerName: "org3", LowerName: "api", Name: "API", GroupID: 4, GroupName: "Payments"},
		{OwnerName: "org3", LowerName: "lost", Name: "lost", GroupID: 5},
	} {
		_, err := x.Insert(r)
		require.NoError(t, err)
	}

	require.NoError(t, addRepoStorageLocation(x))
	require.NoError(t, addRepoStorageLocation(x), "the migration can run again")

	type location struct {
		StorageShare  string
		StorageFolder string
	}
	var got []location
	require.NoError(t, x.Table("repository").OrderBy("id").Cols("storage_share", "storage_folder").Find(&got))
	assert.Equal(t, []location{
		{"", "user2/repo1.git"},
		{"", "org3/payments/api.git"},
		{"", "org3/@5/lost.git"},
	}, got)
}
