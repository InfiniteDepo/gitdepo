// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add backup policies, runs and their objects",
		Upgrade:     addBackupPolicies,
	})
}

type v18zzzzmzcBackupPolicy struct {
	ID          int64              `xorm:"pk autoincr"`
	Name        string             `xorm:"VARCHAR(64) UNIQUE NOT NULL"`
	RepoIDs     []int64            `xorm:"'repo_ids' JSON TEXT"`
	OrgIDs      []int64            `xorm:"'org_ids' JSON TEXT"`
	Schedule    string             `xorm:"VARCHAR(255) NOT NULL"`
	Profile     string             `xorm:"VARCHAR(64) NOT NULL"`
	Prefix      string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	Tier        string             `xorm:"VARCHAR(32) NOT NULL DEFAULT ''"`
	KeepRuns    int                `xorm:"NOT NULL DEFAULT 0"`
	KeepDays    int                `xorm:"NOT NULL DEFAULT 0"`
	Enabled     bool               `xorm:"NOT NULL DEFAULT true"`
	NextRunUnix timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
	CreatedUnix timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
}

func (v18zzzzmzcBackupPolicy) TableName() string { return "backup_policy" }

type v18zzzzmzcBackupRun struct {
	ID            int64              `xorm:"pk autoincr"`
	PolicyID      int64              `xorm:"INDEX NOT NULL"`
	TriggeredBy   string             `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	Status        string             `xorm:"VARCHAR(16) NOT NULL"`
	StartedUnix   timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	FinishedUnix  timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	ReposOK       int                `xorm:"'repos_ok' NOT NULL DEFAULT 0"`
	ReposFailed   int                `xorm:"NOT NULL DEFAULT 0"`
	ObjectsSent   int                `xorm:"NOT NULL DEFAULT 0"`
	BytesUploaded int64              `xorm:"NOT NULL DEFAULT 0"`
	Errors        string             `xorm:"TEXT"`
	Catalog       string             `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
}

func (v18zzzzmzcBackupRun) TableName() string { return "backup_run" }

type v18zzzzmzcBackupRunRepo struct {
	ID            int64  `xorm:"pk autoincr"`
	RunID         int64  `xorm:"INDEX NOT NULL"`
	PolicyID      int64  `xorm:"INDEX(chain) NOT NULL"`
	RepoID        int64  `xorm:"NOT NULL"`
	RepoName      string `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	ChainID       int64  `xorm:"INDEX(chain) NOT NULL"`
	BundleID      int64  `xorm:"NOT NULL"`
	ObjectFormat  string `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	DefaultBranch string `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	Refs          string `xorm:"TEXT"`
	Failed        bool   `xorm:"NOT NULL DEFAULT false"`
}

func (v18zzzzmzcBackupRunRepo) TableName() string { return "backup_run_repo" }

type v18zzzzmzcBackupObject struct {
	ID          int64              `xorm:"pk autoincr"`
	PolicyID    int64              `xorm:"UNIQUE(bundle) INDEX(chain) NOT NULL"`
	RepoID      int64              `xorm:"NOT NULL"`
	RunID       int64              `xorm:"NOT NULL DEFAULT 0"` // the run that uploaded it
	ChainID     int64              `xorm:"INDEX(chain) NOT NULL"`
	BundleID    int64              `xorm:"UNIQUE(bundle) NOT NULL"`
	ObjectKey   string             `xorm:"VARCHAR(512) NOT NULL"`
	Checksum    string             `xorm:"VARCHAR(64) NOT NULL"`
	Size        int64              `xorm:"NOT NULL DEFAULT 0"`
	Tier        string             `xorm:"VARCHAR(32) NOT NULL DEFAULT ''"`
	CreatedUnix timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzzmzcBackupObject) TableName() string { return "backup_object" }

func addBackupPolicies(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzmzcBackupPolicy), new(v18zzzzmzcBackupRun), new(v18zzzzmzcBackupRunRepo), new(v18zzzzmzcBackupObject))
}
