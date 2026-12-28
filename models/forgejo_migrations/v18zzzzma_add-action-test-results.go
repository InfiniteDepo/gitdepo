// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add action_test_report and action_test_case (test results of Actions runs)",
		Upgrade:     addActionTestResults,
	})
}

type v18zzzzmaActionTestReport struct {
	ID        int64
	RepoID    int64              `xorm:"index NOT NULL"`
	RunID     int64              `xorm:"index NOT NULL"`
	JobID     int64              `xorm:"NOT NULL"`
	TaskID    int64              `xorm:"index NOT NULL"`
	Name      string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	Total     int                `xorm:"NOT NULL DEFAULT 0"`
	Failed    int                `xorm:"NOT NULL DEFAULT 0"`
	Skipped   int                `xorm:"NOT NULL DEFAULT 0"`
	Passed    int                `xorm:"NOT NULL DEFAULT 0"`
	Duration  int64              `xorm:"NOT NULL DEFAULT 0"`
	TextBytes int64              `xorm:"NOT NULL DEFAULT 0"`
	Created   timeutil.TimeStamp `xorm:"created"`
}

func (v18zzzzmaActionTestReport) TableName() string {
	return "action_test_report"
}

type v18zzzzmaActionTestCase struct {
	ID         int64
	ReportID   int64              `xorm:"index NOT NULL"`
	RunID      int64              `xorm:"index NOT NULL"`
	TaskID     int64              `xorm:"index NOT NULL"`
	RepoID     int64              `xorm:"index(history) index(commit) NOT NULL"`
	WorkflowID string             `xorm:"VARCHAR(255) index(history) index(commit) NOT NULL"`
	CommitSHA  string             `xorm:"VARCHAR(64) index(commit) NOT NULL"`
	CaseKey    string             `xorm:"VARCHAR(64) index(history) index(commit) NOT NULL"`
	FromFork   bool               `xorm:"NOT NULL DEFAULT false"`
	Suite      string             `xorm:"TEXT"`
	Name       string             `xorm:"TEXT"`
	Status     int                `xorm:"NOT NULL"`
	Duration   int64              `xorm:"NOT NULL DEFAULT 0"`
	Message    string             `xorm:"TEXT"`
	Details    string             `xorm:"TEXT"`
	Created    timeutil.TimeStamp `xorm:"created"`
}

func (v18zzzzmaActionTestCase) TableName() string {
	return "action_test_case"
}

func addActionTestResults(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzmaActionTestReport), new(v18zzzzmaActionTestCase))
}
