// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_addRematchSilent(t *testing.T) {
	type VulnerabilityMirrorStatus struct {
		ID             int64
		Ecosystem      string `xorm:"VARCHAR(16) UNIQUE NOT NULL"`
		RematchPending bool   `xorm:"NOT NULL DEFAULT false"`
	}
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(VulnerabilityMirrorStatus))
	defer deferable()
	require.NotNil(t, x)
	_, err := x.Exec("INSERT INTO vulnerability_mirror_status (ecosystem, rematch_pending) VALUES ('npm', ?)", true)
	require.NoError(t, err)

	require.NoError(t, addRematchSilent(x))
	require.NoError(t, addRematchSilent(x), "the migration can run again")

	count, err := x.Table("vulnerability_mirror_status").Where("ecosystem = 'npm' AND rematch_silent = ?", false).Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
}
