// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_addBitbucketRefs(t *testing.T) {
	type BitbucketOrigin struct {
		ID         int64
		ProjectKey string `xorm:"UNIQUE(s) NOT NULL"`
		Slug       string `xorm:"UNIQUE(s) NOT NULL"`
		Server     string `xorm:"UNIQUE(s) NOT NULL"`
		RepoID     int64  `xorm:"INDEX NOT NULL DEFAULT 0"`
	}
	type BitbucketImportUser struct {
		ID          int64
		Server      string `xorm:"UNIQUE(s) NOT NULL"`
		BitbucketID int64  `xorm:"UNIQUE(s) NOT NULL"`
		UserID      int64  `xorm:"INDEX NOT NULL"`
	}
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(BitbucketOrigin), new(BitbucketImportUser))
	defer deferable()
	require.NotNil(t, x)
	_, err := x.Exec("INSERT INTO bitbucket_origin (project_key, slug, server, repo_id) VALUES ('KEY', 'svc', 'https://bb', 7)")
	require.NoError(t, err)
	_, err = x.Exec("INSERT INTO bitbucket_import_user (server, bitbucket_id, user_id) VALUES ('https://bb', 3, 4)")
	require.NoError(t, err)

	require.NoError(t, addBitbucketRefs(x))
	require.NoError(t, addBitbucketRefs(x), "the migration can run again")

	count, err := x.Table("bitbucket_origin").Where("repo_id = 7 AND refs_sync_owed = ?", false).Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
	count, err = x.Table("bitbucket_import_user").Where("user_id = 4 AND merged = ?", false).Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
	_, err = x.Exec("INSERT INTO bitbucket_origin (project_key, slug, server) VALUES ('KEY', 'svc', 'https://bb')")
	require.Error(t, err, "bitbucket_origin keeps its unique key")
	_, err = x.Exec("INSERT INTO bitbucket_import_user (server, bitbucket_id, user_id) VALUES ('https://bb', 3, 5)")
	require.Error(t, err, "bitbucket_import_user keeps its unique key")
	_, err = x.Exec("INSERT INTO bitbucket_ref (repo_id, name, bitbucket, sync_from) VALUES (7, 'refs/heads/main', 'abc', 'def')")
	require.NoError(t, err)
	_, err = x.Exec("INSERT INTO bitbucket_ref (repo_id, name) VALUES (7, 'refs/heads/main')")
	require.Error(t, err, "one row per repository and ref")
}
