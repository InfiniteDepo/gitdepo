// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add code_scanning_analysis, code_scanning_alert, code_scanning_alert_instance and code_scanning_alert_index (code scanning alerts from SARIF uploads)",
		Upgrade:     addCodeScanning,
	})
}

type v18zzzzmzlAnalysis struct {
	ID           int64              `xorm:"pk autoincr"`
	RepoID       int64              `xorm:"INDEX(repo_key) NOT NULL"`
	AnalysisKey  string             `xorm:"VARCHAR(64) INDEX(repo_key) NOT NULL"`
	ToolName     string             `xorm:"VARCHAR(128) NOT NULL"`
	ToolVersion  string             `xorm:"VARCHAR(128) NOT NULL DEFAULT ''"`
	Ref          string             `xorm:"VARCHAR(255) NOT NULL"`
	Category     string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	CommitSHA    string             `xorm:"VARCHAR(64) NOT NULL"`
	ResultsCount int                `xorm:"NOT NULL DEFAULT 0"`
	UploaderID   int64              `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created"`
}

func (v18zzzzmzlAnalysis) TableName() string { return "code_scanning_analysis" }

type v18zzzzmzlAlert struct {
	ID               int64              `xorm:"pk autoincr"`
	RepoID           int64              `xorm:"UNIQUE(repo_finding) UNIQUE(repo_index) INDEX(repo_state) NOT NULL"`
	Index            int64              `xorm:"UNIQUE(repo_index) NOT NULL"`
	ToolName         string             `xorm:"VARCHAR(128) UNIQUE(repo_finding) NOT NULL"`
	RuleID           string             `xorm:"VARCHAR(255) UNIQUE(repo_finding) NOT NULL"`
	Fingerprint      string             `xorm:"VARCHAR(64) UNIQUE(repo_finding) NOT NULL"`
	State            string             `xorm:"VARCHAR(16) INDEX(repo_state) NOT NULL DEFAULT 'open'"`
	RuleName         string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	RuleDescription  string             `xorm:"TEXT"`
	Level            string             `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	SecuritySeverity string             `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	ToolVersion      string             `xorm:"VARCHAR(128) NOT NULL DEFAULT ''"`
	Message          string             `xorm:"TEXT"`
	Path             string             `xorm:"TEXT"`
	StartLine        int                `xorm:"NOT NULL DEFAULT 0"`
	EndLine          int                `xorm:"NOT NULL DEFAULT 0"`
	StartColumn      int                `xorm:"NOT NULL DEFAULT 0"`
	EndColumn        int                `xorm:"NOT NULL DEFAULT 0"`
	Ref              string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	CommitSHA        string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	FirstSeenCommit  string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	FixedCommit      string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	FixedUnix        timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	DismissedReason  string             `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	DismissedComment string             `xorm:"TEXT"`
	DismissedByID    int64              `xorm:"NOT NULL DEFAULT 0"`
	DismissedUnix    timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix      timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix      timeutil.TimeStamp `xorm:"updated"`
}

func (v18zzzzmzlAlert) TableName() string { return "code_scanning_alert" }

type v18zzzzmzlInstance struct {
	ID          int64              `xorm:"pk autoincr"`
	AlertID     int64              `xorm:"UNIQUE(alert_key) NOT NULL"`
	RepoID      int64              `xorm:"INDEX(repo_key_state) NOT NULL"`
	AnalysisKey string             `xorm:"VARCHAR(64) UNIQUE(alert_key) INDEX(repo_key_state) NOT NULL"`
	Ref         string             `xorm:"VARCHAR(255) NOT NULL"`
	Category    string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	State       string             `xorm:"VARCHAR(16) INDEX(repo_key_state) NOT NULL DEFAULT 'open'"`
	FixedCommit string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

func (v18zzzzmzlInstance) TableName() string { return "code_scanning_alert_instance" }

type v18zzzzmzlAlertIndex struct {
	GroupID  int64 `xorm:"pk"`
	MaxIndex int64 `xorm:"index"`
}

func (v18zzzzmzlAlertIndex) TableName() string { return "code_scanning_alert_index" }

func addCodeScanning(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzmzlAnalysis), new(v18zzzzmzlAlert), new(v18zzzzmzlInstance), new(v18zzzzmzlAlertIndex))
}
