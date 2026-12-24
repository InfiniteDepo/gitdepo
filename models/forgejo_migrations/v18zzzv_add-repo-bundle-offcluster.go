// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add the off-cluster copy columns to repo_bundle",
		Upgrade:     addRepoBundleOffCluster,
	})
}

type v18zzzvRepoBundle struct {
	OffClusterUnix     timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
	OffClusterUntil    timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	OffClusterAttempts int                `xorm:"NOT NULL DEFAULT 0"`
	OffClusterError    string             `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	LocalGone          bool               `xorm:"NOT NULL DEFAULT false"`
}

func (v18zzzvRepoBundle) TableName() string {
	return "repo_bundle"
}

func addRepoBundleOffCluster(x *xorm.Engine) error {
	return x.Sync(new(v18zzzvRepoBundle))
}
