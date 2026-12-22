// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_addDismissStaleApprovalsMode(t *testing.T) {
	type ProtectedBranch struct {
		ID         int64  `xorm:"pk autoincr"`
		RepoID     int64  `xorm:"UNIQUE(s)"`
		BranchName string `xorm:"UNIQUE(s)"`
	}
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(ProtectedBranch))
	defer deferable()
	require.NotNil(t, x)
	_, err := x.Exec("INSERT INTO protected_branch (repo_id, branch_name) VALUES (1, 'main')")
	require.NoError(t, err)

	require.NoError(t, addDismissStaleApprovalsMode(x))
	require.NoError(t, addDismissStaleApprovalsMode(x), "the migration can run again")

	count, err := x.Table("protected_branch").Where("repo_id = 1 AND dismiss_stale_approvals_mode = ''").Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count, "existing rules keep dismissing the approvals whose diff changed")
}
