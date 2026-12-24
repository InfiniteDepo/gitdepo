// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add repo_move.bytes_copied (the progress of a move)",
		Upgrade:     addRepoMoveBytesCopied,
	})
}

type v18zzzmRepoMove struct {
	BytesCopied int64 `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzmRepoMove) TableName() string {
	return "repo_move"
}

func addRepoMoveBytesCopied(x *xorm.Engine) error {
	return x.Sync(new(v18zzzmRepoMove))
}
