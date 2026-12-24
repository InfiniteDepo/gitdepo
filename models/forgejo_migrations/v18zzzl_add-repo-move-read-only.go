// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add repo_move.read_only (a repository refuses changes while it is copied)",
		Upgrade:     addRepoMoveReadOnly,
	})
}

type v18zzzlRepoMove struct {
	ReadOnly bool `xorm:"NOT NULL DEFAULT false"`
}

func (v18zzzlRepoMove) TableName() string {
	return "repo_move"
}

func addRepoMoveReadOnly(x *xorm.Engine) error {
	return x.Sync(new(v18zzzlRepoMove))
}
