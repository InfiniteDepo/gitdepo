// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add repo_group.share and repo_move.group_id (a project's storage after a move to another organization)",
		Upgrade:     addProjectShare,
	})
}

type v18zzzpRepoGroup struct {
	Share string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
}

func (v18zzzpRepoGroup) TableName() string {
	return "repo_group"
}

type v18zzzpRepoMove struct {
	GroupID int64 `xorm:"INDEX NOT NULL DEFAULT 0"`
}

func (v18zzzpRepoMove) TableName() string {
	return "repo_move"
}

func addProjectShare(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true}, new(v18zzzpRepoGroup), new(v18zzzpRepoMove))
	return err
}
