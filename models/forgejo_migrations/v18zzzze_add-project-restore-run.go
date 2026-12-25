// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add project_restore_run (background project restores and their reports)",
		Upgrade:     addProjectRestoreRun,
	})
}

type v18zzzzeProjectRestoreRun struct {
	ID          int64  `xorm:"pk autoincr"`
	GroupID     int64  `xorm:"INDEX NOT NULL"`
	SnapshotID  int64  `xorm:"NOT NULL DEFAULT 0"`
	NewProject  string `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	DryRun      bool   `xorm:"NOT NULL DEFAULT false"`
	DoerID      int64  `xorm:"NOT NULL DEFAULT 0"`
	Status      string `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	Report      string `xorm:"LONGTEXT"`
	Error       string `xorm:"LONGTEXT"`
	CreatedUnix int64  `xorm:"NOT NULL DEFAULT 0"`
	UpdatedUnix int64  `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzzeProjectRestoreRun) TableName() string {
	return "project_restore_run"
}

func addProjectRestoreRun(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzeProjectRestoreRun))
}
