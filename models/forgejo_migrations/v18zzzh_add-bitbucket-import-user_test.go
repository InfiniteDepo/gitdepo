// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/require"
)

func Test_addBitbucketImportUser(t *testing.T) {
	x, deferable := migration_tests.PrepareTestEnv(t, 0)
	defer deferable()
	require.NotNil(t, x)

	require.NoError(t, addBitbucketImportUser(x))
	require.NoError(t, addBitbucketImportUser(x), "the migration can run again")

	_, err := x.Exec("INSERT INTO bitbucket_import_user (server, bitbucket_id, slug, user_id) VALUES ('https://bb.example.com', 7, 'jdoe', 40)")
	require.NoError(t, err)
	_, err = x.Exec("INSERT INTO bitbucket_import_user (server, bitbucket_id, slug, user_id) VALUES ('https://bb.example.com', 7, 'jdoe', 41)")
	require.Error(t, err, "one row per Bitbucket user")
}
