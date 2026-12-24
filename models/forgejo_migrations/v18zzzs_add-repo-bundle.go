// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add repo_bundle, the per-repository backup bundles",
		Upgrade:     addRepoBundle,
	})
}

type v18zzzsRepoBundle struct {
	ID            int64              `xorm:"pk autoincr"`
	RepoID        int64              `xorm:"INDEX NOT NULL"`
	FullID        int64              `xorm:"INDEX NOT NULL DEFAULT 0"`
	RepoName      string             `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	ObjectFormat  string             `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	DefaultBranch string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	Refs          map[string]string  `xorm:"JSON TEXT"`
	Path          string             `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	SHA256        string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	Size          int64              `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix   timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
}

func (v18zzzsRepoBundle) TableName() string {
	return "repo_bundle"
}

func addRepoBundle(x *xorm.Engine) error {
	return x.Sync(new(v18zzzsRepoBundle))
}
