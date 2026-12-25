// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add project_snapshot.writes_paused (snapshots taken with writes paused)",
		Upgrade:     addProjectSnapshotWritesPaused,
	})
}

type v18zzzzjdProjectSnapshot struct {
	WritesPaused bool `xorm:"NOT NULL DEFAULT false"`
}

func (v18zzzzjdProjectSnapshot) TableName() string {
	return "project_snapshot"
}

func addProjectSnapshotWritesPaused(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzjdProjectSnapshot))
}
