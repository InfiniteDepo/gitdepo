// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type v18zzzcOldProtectedBranch struct {
	ID       int64  `xorm:"pk autoincr"`
	RepoID   int64  `xorm:"UNIQUE(s)"`
	RuleName string `xorm:"'branch_name' UNIQUE(s)"`
}

func (v18zzzcOldProtectedBranch) TableName() string {
	return "protected_branch"
}

func Test_addDefaultBranchProtection(t *testing.T) {
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(v18zzzcOldProtectedBranch), new(v18zzzcSystemSetting))
	defer deferable()
	require.NotNil(t, x)
	_, err := x.Exec("INSERT INTO protected_branch (repo_id, branch_name) VALUES (1, 'main')")
	require.NoError(t, err)

	require.NoError(t, addDefaultBranchProtection(x))
	require.NoError(t, addDefaultBranchProtection(x), "the migration can run again")

	count, err := x.Table("protected_branch").Where("repo_id = 1 AND default_branch_protection = ?", false).Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count, "existing rules are no default branch protection")

	var settings []v18zzzcSystemSetting
	require.NoError(t, x.Find(&settings))
	require.Len(t, settings, 1)
	assert.Equal(t, "repository.default_branch_protection", settings[0].SettingKey)
	assert.JSONEq(t, `{"mode":"off"}`, settings[0].SettingValue, "an existing install keeps creating unprotected repositories")
}
