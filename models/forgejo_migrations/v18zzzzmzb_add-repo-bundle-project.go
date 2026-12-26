// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add the owner and project of the repository to repo_bundle",
		Upgrade:     addRepoBundleProject,
	})
}

type v18zzzzmzbRepoBundle struct {
	OwnerID int64 `xorm:"NOT NULL DEFAULT 0"`
	GroupID int64 `xorm:"INDEX NOT NULL DEFAULT 0"`
}

func (v18zzzzmzbRepoBundle) TableName() string {
	return "repo_bundle"
}

func addRepoBundleProject(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzmzbRepoBundle))
}
