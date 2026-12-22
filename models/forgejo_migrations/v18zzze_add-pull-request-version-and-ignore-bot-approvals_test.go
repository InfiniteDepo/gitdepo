// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_addPullRequestVersionAndIgnoreBotApprovals(t *testing.T) {
	type PullRequest struct {
		ID      int64 `xorm:"pk autoincr"`
		IssueID int64 `xorm:"INDEX"`
	}
	type ProtectedBranch struct {
		ID       int64  `xorm:"pk autoincr"`
		RepoID   int64  `xorm:"UNIQUE(s)"`
		RuleName string `xorm:"UNIQUE(s)"`
	}
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(PullRequest), new(ProtectedBranch))
	defer deferable()
	require.NotNil(t, x)
	_, err := x.Exec("INSERT INTO pull_request (issue_id) VALUES (1)")
	require.NoError(t, err)
	_, err = x.Exec("INSERT INTO protected_branch (repo_id, rule_name) VALUES (1, 'main')")
	require.NoError(t, err)

	require.NoError(t, addPullRequestVersionAndIgnoreBotApprovals(x))
	require.NoError(t, addPullRequestVersionAndIgnoreBotApprovals(x), "the migration can run again")

	count, err := x.Table("pull_request").Where("issue_id = 1 AND version = 0").Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count, "existing pull requests start at version 0")
	count, err = x.Table("protected_branch").Where("repo_id = 1 AND ignore_bot_approvals = ?", false).Count()
	require.NoError(t, err)
	assert.EqualValues(t, 1, count, "existing rules keep counting bot approvals")
}
