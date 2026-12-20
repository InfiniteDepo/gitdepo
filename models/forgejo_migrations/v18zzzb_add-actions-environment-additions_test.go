// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type v18zzzbOldActionEnvironmentReviewer struct {
	ID            int64 `xorm:"pk autoincr"`
	EnvironmentID int64 `xorm:"INDEX UNIQUE(environment_user_team) NOT NULL DEFAULT 0"`
	UserID        int64 `xorm:"UNIQUE(environment_user_team) NOT NULL DEFAULT 0"`
	TeamID        int64 `xorm:"INDEX UNIQUE(environment_user_team) NOT NULL DEFAULT 0"`
}

func (v18zzzbOldActionEnvironmentReviewer) TableName() string {
	return "action_environment_reviewer"
}

type v18zzzbOldActionDeployment struct {
	ID         int64 `xorm:"pk autoincr"`
	ReviewedBy int64 `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzbOldActionDeployment) TableName() string {
	return "action_deployment"
}

func Test_addActionsEnvironmentAdditions(t *testing.T) {
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(v18zzzbOldActionEnvironmentReviewer), new(v18zzzbOldActionDeployment))
	defer deferable()
	require.NotNil(t, x)
	_, err := x.Exec("INSERT INTO action_environment_reviewer (environment_id, user_id) VALUES (1, 2)")
	require.NoError(t, err)
	_, err = x.Exec("INSERT INTO action_deployment (reviewed_by) VALUES (2)")
	require.NoError(t, err)

	require.NoError(t, addActionsEnvironmentAdditions(x))
	require.NoError(t, addActionsEnvironmentAdditions(x), "the migration can run again")

	count, err := x.Table("action_environment_reviewer").Where("environment_id = 1 AND user_id = 2 AND addition_id = 0").Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count, "existing reviewers are an environment's own")
	count, err = x.Table("action_deployment").Where("reviewed_by = 2 AND partial_reviewed_by = 0").Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)

	// the same user in two additions, but once per addition
	_, err = x.Exec("INSERT INTO action_environment_reviewer (environment_id, user_id, addition_id) VALUES (0, 2, 1), (0, 2, 2)")
	require.NoError(t, err)
	_, err = x.Exec("INSERT INTO action_environment_reviewer (environment_id, user_id, addition_id) VALUES (0, 2, 1)")
	require.Error(t, err)
	_, err = x.Exec("INSERT INTO action_environment_addition (environment_id, repo_id) VALUES (1, 1)")
	require.NoError(t, err)
	_, err = x.Exec("INSERT INTO action_environment_addition (environment_id, repo_id) VALUES (1, 1)")
	require.Error(t, err)
}
