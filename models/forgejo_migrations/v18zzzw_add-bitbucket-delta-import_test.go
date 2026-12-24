// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_addBitbucketDeltaImport(t *testing.T) {
	type BitbucketOrigin struct {
		ID         int64
		ProjectKey string `xorm:"UNIQUE(s) NOT NULL"`
		Slug       string `xorm:"UNIQUE(s) NOT NULL"`
		Server     string `xorm:"UNIQUE(s) NOT NULL"`
		RepoID     int64  `xorm:"INDEX NOT NULL DEFAULT 0"`
	}
	type BitbucketImportCursor struct {
		ID          int64
		ProjectKey  string `xorm:"UNIQUE(s) NOT NULL"`
		Slug        string `xorm:"UNIQUE(s) NOT NULL"`
		Server      string `xorm:"UNIQUE(s) NOT NULL"`
		PullRequest int64  `xorm:"NOT NULL DEFAULT 0"`
	}
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(BitbucketOrigin), new(BitbucketImportCursor))
	defer deferable()
	require.NotNil(t, x)
	_, err := x.Exec("INSERT INTO bitbucket_origin (project_key, slug, server, repo_id) VALUES ('KEY', 'svc', 'https://bb', 7)")
	require.NoError(t, err)

	require.NoError(t, addBitbucketDeltaImport(x))
	require.NoError(t, addBitbucketDeltaImport(x), "the migration can run again")

	count, err := x.Table("bitbucket_origin").Where("repo_id = 7 AND pull_updated = 0").Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
	for _, table := range []string{"bitbucket_origin", "bitbucket_import_cursor"} {
		_, err = x.Exec("INSERT INTO " + table + " (project_key, slug, server) VALUES ('DUP', 'svc', 'https://bb')")
		require.NoError(t, err)
		_, err = x.Exec("INSERT INTO " + table + " (project_key, slug, server) VALUES ('DUP', 'svc', 'https://bb')")
		require.Error(t, err, "%s keeps its unique key", table)
	}
	_, err = x.Exec("INSERT INTO bitbucket_imported (repo_id, issue_id, kind, bitbucket_id) VALUES (7, 1, 1, 5)")
	require.NoError(t, err)
	_, err = x.Exec("INSERT INTO bitbucket_imported (repo_id, issue_id, kind, bitbucket_id) VALUES (7, 1, 1, 5)")
	require.Error(t, err, "one row per issue, kind and Bitbucket ID")
}
