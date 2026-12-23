// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type v18zzzkCodeBefore struct {
	ID   int64
	Code string
}

func (v18zzzkCodeBefore) TableName() string { return "oauth2_authorization_code" }

func Test_addOAuth2CodeResource(t *testing.T) {
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(v18zzzkCodeBefore))
	defer deferable()
	require.NotNil(t, x)
	_, err := x.Exec("INSERT INTO oauth2_authorization_code (code) VALUES ('c')")
	require.NoError(t, err)

	require.NoError(t, addOAuth2CodeResource(x))
	require.NoError(t, addOAuth2CodeResource(x), "the migration can run again")

	count, err := x.Table("oauth2_authorization_code").Where("code = 'c' AND resource = ''").Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
}
