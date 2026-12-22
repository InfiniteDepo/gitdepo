// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import "code.forgejo.org/xorm/xorm"

func init() {
	registerMigration(&Migration{
		Description: "add pull_request.version (optimistic locking) and protected_branch.ignore_bot_approvals (count only approvals from humans)",
		Upgrade:     addPullRequestVersionAndIgnoreBotApprovals,
	})
}

type v18zzzePullRequest struct {
	Version int64 `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzePullRequest) TableName() string {
	return "pull_request"
}

type v18zzzeProtectedBranch struct {
	IgnoreBotApprovals bool `xorm:"NOT NULL DEFAULT false"`
}

func (v18zzzeProtectedBranch) TableName() string {
	return "protected_branch"
}

func addPullRequestVersionAndIgnoreBotApprovals(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true}, new(v18zzzePullRequest), new(v18zzzeProtectedBranch))
	return err
}
