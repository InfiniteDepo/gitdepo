// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/require"
)

func Test_addBitbucketImportCursor(t *testing.T) {
	x, deferable := migration_tests.PrepareTestEnv(t, 0)
	defer deferable()
	require.NotNil(t, x)

	require.NoError(t, addBitbucketImportCursor(x))
	require.NoError(t, addBitbucketImportCursor(x), "the migration can run again")

	_, err := x.Exec("INSERT INTO bitbucket_import_cursor (project_key, slug, server, phase) VALUES ('PAY', 'api', 'https://bb.example.com', 'git')")
	require.NoError(t, err)
	_, err = x.Exec("INSERT INTO bitbucket_import_cursor (project_key, slug, server, phase) VALUES ('PAY', 'api', 'https://bb.example.com', 'git')")
	require.Error(t, err, "one cursor per Bitbucket repository")
}
