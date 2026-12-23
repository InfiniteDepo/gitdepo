// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_addTaskUpdated(t *testing.T) {
	type Task struct {
		ID     int64
		Status int `xorm:"index"`
	}
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(Task))
	defer deferable()
	require.NotNil(t, x)
	_, err := x.Exec("INSERT INTO task (status) VALUES (1)")
	require.NoError(t, err)

	require.NoError(t, addTaskUpdated(x))
	require.NoError(t, addTaskUpdated(x), "the migration can run again")

	count, err := x.Table("task").Where("status = 1 AND updated = 0").Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
}
