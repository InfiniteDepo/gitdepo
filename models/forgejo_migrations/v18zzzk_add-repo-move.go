// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add repo_move (moves of a repository between storage locations)",
		Upgrade:     addRepoMove,
	})
}

type v18zzzkRepoMove struct {
	ID           int64              `xorm:"pk autoincr"`
	RepoID       int64              `xorm:"INDEX NOT NULL"`
	Active       int64              `xorm:"UNIQUE NOT NULL"`
	DoerID       int64              `xorm:"NOT NULL DEFAULT 0"`
	State        string             `xorm:"VARCHAR(16) INDEX NOT NULL"`
	SourceShare  string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	SourceFolder string             `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	TargetShare  string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	TargetFolder string             `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	RollbackOf   int64              `xorm:"NOT NULL DEFAULT 0"`
	Rounds       int                `xorm:"NOT NULL DEFAULT 0"`
	Error        string             `xorm:"TEXT"`
	RetainUntil  timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
	Created      timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	Updated      timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
	Finished     timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzkRepoMove) TableName() string {
	return "repo_move"
}

func addRepoMove(x *xorm.Engine) error {
	return x.Sync(new(v18zzzkRepoMove))
}
