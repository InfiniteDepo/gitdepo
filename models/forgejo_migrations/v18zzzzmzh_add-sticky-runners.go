// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add action_run.sticky_runner_id and action_run_job.sticky (sticky runners)",
		Upgrade:     addStickyRunners,
	})
}

type v18zzzzmzhActionRun struct {
	StickyRunnerID int64 `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzzmzhActionRun) TableName() string {
	return "action_run"
}

type v18zzzzmzhActionRunJob struct {
	Sticky int `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzzmzhActionRunJob) TableName() string {
	return "action_run_job"
}

func addStickyRunners(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true}, new(v18zzzzmzhActionRun), new(v18zzzzmzhActionRunJob))
	return err
}
