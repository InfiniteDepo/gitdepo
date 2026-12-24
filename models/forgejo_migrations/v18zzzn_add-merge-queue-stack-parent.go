// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import "code.forgejo.org/xorm/xorm"

func init() {
	registerMigration(&Migration{
		Description: "add the stack parent to merge queue entries",
		Upgrade:     addMergeQueueStackParent,
	})
}

type v18zzznMergeQueueEntry struct {
	StackParentID   int64  `xorm:"NOT NULL DEFAULT 0"`
	StackParentHead string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
}

func (v18zzznMergeQueueEntry) TableName() string {
	return "merge_queue_entry"
}

func addMergeQueueStackParent(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true}, new(v18zzznMergeQueueEntry))
	return err
}
