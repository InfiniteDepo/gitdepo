// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type v18zzzkGrantBefore struct {
	ID            int64
	UserID        int64 `xorm:"INDEX unique(user_application)"`
	ApplicationID int64 `xorm:"INDEX unique(user_application)"`
}

func (v18zzzkGrantBefore) TableName() string { return "oauth2_grant" }

func Test_addOAuth2GrantResource(t *testing.T) {
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(v18zzzkGrantBefore))
	defer deferable()
	require.NotNil(t, x)
	_, err := x.Exec("INSERT INTO oauth2_grant (user_id, application_id) VALUES (1, 2)")
	require.NoError(t, err)

	require.NoError(t, addOAuth2GrantResource(x))
	require.NoError(t, addOAuth2GrantResource(x), "the migration can run again")

	count, err := x.Table("oauth2_grant").Where("user_id = 1 AND application_id = 2 AND resource = ''").Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
	exists, err := indexExists(x, "oauth2_grant", "UQE_oauth2_grant_user_application")
	require.NoError(t, err)
	assert.False(t, exists, "the old unique key is gone")

	// a second grant of the same user and application, for another resource
	_, err = x.Exec("INSERT INTO oauth2_grant (user_id, application_id, resource) VALUES (1, 2, 'https://example.com/api/mcp')")
	require.NoError(t, err)
	_, err = x.Exec("INSERT INTO oauth2_grant (user_id, application_id, resource) VALUES (1, 2, '')")
	require.Error(t, err, "one grant per user, application and resource")
}

func Test_addOAuth2GrantResourceWithoutTable(t *testing.T) {
	x, deferable := migration_tests.PrepareTestEnv(t, 0)
	defer deferable()
	require.NotNil(t, x)
	require.NoError(t, addOAuth2GrantResource(x))
	exists, err := x.IsTableExist("oauth2_grant")
	require.NoError(t, err)
	assert.False(t, exists, "left to the final sync, which creates it with its primary key")
}
