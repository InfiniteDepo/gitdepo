// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import "code.forgejo.org/xorm/xorm"

func init() {
	registerMigration(&Migration{
		Description: "add a version to pull requests and the option to ignore approvals of bot accounts",
		Upgrade:     addPullRequestVersion,
	})
}

type v18zzzdPullRequest struct {
	Version int64 `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzdPullRequest) TableName() string {
	return "pull_request"
}

type v18zzzdProtectedBranch struct {
	IgnoreBotApprovals bool `xorm:"NOT NULL DEFAULT false"`
}

func (v18zzzdProtectedBranch) TableName() string {
	return "protected_branch"
}

func addPullRequestVersion(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true}, new(v18zzzdPullRequest), new(v18zzzdProtectedBranch))
	return err
}
