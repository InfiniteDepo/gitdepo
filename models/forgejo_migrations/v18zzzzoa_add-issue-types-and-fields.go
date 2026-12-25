// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add issue types and custom fields of organizations (issue_type, issue_field, issue_field_option, issue_field_value, issue.type_id)",
		Upgrade:     addIssueTypesAndFields,
	})
}

type v18zzzzoaIssueType struct {
	ID          int64              `xorm:"pk autoincr"`
	OrgID       int64              `xorm:"UNIQUE(s) NOT NULL"`
	Name        string             `xorm:"VARCHAR(50) NOT NULL"`
	LowerName   string             `xorm:"UNIQUE(s) VARCHAR(50) NOT NULL"`
	Icon        string             `xorm:"VARCHAR(50) NOT NULL DEFAULT ''"`
	Color       string             `xorm:"VARCHAR(7) NOT NULL DEFAULT ''"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

func (v18zzzzoaIssueType) TableName() string {
	return "issue_type"
}

type v18zzzzoaIssueField struct {
	ID          int64              `xorm:"pk autoincr"`
	OrgID       int64              `xorm:"UNIQUE(s) NOT NULL"`
	Name        string             `xorm:"VARCHAR(50) NOT NULL"`
	LowerName   string             `xorm:"UNIQUE(s) VARCHAR(50) NOT NULL"`
	Type        string             `xorm:"VARCHAR(16) NOT NULL"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

func (v18zzzzoaIssueField) TableName() string {
	return "issue_field"
}

type v18zzzzoaIssueFieldOption struct {
	ID        int64  `xorm:"pk autoincr"`
	FieldID   int64  `xorm:"UNIQUE(s) NOT NULL"`
	Name      string `xorm:"VARCHAR(50) NOT NULL"`
	LowerName string `xorm:"UNIQUE(s) VARCHAR(50) NOT NULL"`
	Sort      int    `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzzoaIssueFieldOption) TableName() string {
	return "issue_field_option"
}

type v18zzzzoaIssueFieldValue struct {
	ID       int64  `xorm:"pk autoincr"`
	IssueID  int64  `xorm:"UNIQUE(s) NOT NULL"`
	FieldID  int64  `xorm:"UNIQUE(s) INDEX NOT NULL"`
	OptionID int64  `xorm:"INDEX NOT NULL DEFAULT 0"`
	Value    string `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
}

func (v18zzzzoaIssueFieldValue) TableName() string {
	return "issue_field_value"
}

type v18zzzzoaIssue struct {
	TypeID int64 `xorm:"INDEX NOT NULL DEFAULT 0"`
}

func (v18zzzzoaIssue) TableName() string {
	return "issue"
}

func addIssueTypesAndFields(x *xorm.Engine) error {
	if err := x.Sync(new(v18zzzzoaIssueType), new(v18zzzzoaIssueField), new(v18zzzzoaIssueFieldOption), new(v18zzzzoaIssueFieldValue)); err != nil {
		return err
	}
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true}, new(v18zzzzoaIssue))
	return err
}
