// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add required_workflow and action_run.required_workflow_id (required workflows)",
		Upgrade:     addRequiredWorkflows,
	})
}

type v18zzzzlcRequiredWorkflow struct {
	ID             int64   `xorm:"pk autoincr"`
	OwnerID        int64   `xorm:"index unique(owner_name) NOT NULL DEFAULT 0"`
	Name           string  `xorm:"unique(owner_name) NOT NULL"`
	RepoID         int64   `xorm:"index NOT NULL"`
	Path           string  `xorm:"NOT NULL"`
	Ref            string  `xorm:"NOT NULL"`
	TargetType     int     `xorm:"NOT NULL DEFAULT 0"`
	TargetRepoIDs  []int64 `xorm:"JSON TEXT"`
	TargetPattern  string
	BranchPatterns []string `xorm:"JSON TEXT"`
	CreatorID      int64
	Created        timeutil.TimeStamp `xorm:"created"`
}

func (v18zzzzlcRequiredWorkflow) TableName() string {
	return "required_workflow"
}

type v18zzzzlcActionRun struct {
	RequiredWorkflowID         int64  `xorm:"NOT NULL DEFAULT 0 index"`
	RequiredWorkflowRepoID     int64  `xorm:"NOT NULL DEFAULT 0"`
	RequiredWorkflowBaseBranch string `xorm:"NOT NULL DEFAULT ''"`
}

func (v18zzzzlcActionRun) TableName() string {
	return "action_run"
}

func addRequiredWorkflows(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true}, new(v18zzzzlcRequiredWorkflow), new(v18zzzzlcActionRun))
	return err
}
