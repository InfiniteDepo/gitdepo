// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add task.updated (the heartbeat of a running migration)",
		Upgrade:     addTaskUpdated,
	})
}

type v18zzziTask struct {
	Updated timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
}

func (v18zzziTask) TableName() string {
	return "task"
}

func addTaskUpdated(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true}, new(v18zzziTask))
	return err
}
