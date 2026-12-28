// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add action_secure_file (secure files of Actions, encrypted)",
		Upgrade:     addActionSecureFile,
	})
}

type v18zzzzmzjActionSecureFile struct {
	ID           int64              `xorm:"pk autoincr"`
	OwnerID      int64              `xorm:"UNIQUE(owner_repo_name) NOT NULL DEFAULT 0"`
	RepoID       int64              `xorm:"INDEX UNIQUE(owner_repo_name) NOT NULL DEFAULT 0"`
	Name         string             `xorm:"UNIQUE(owner_repo_name) NOT NULL"`
	Description  string             `xorm:"TEXT"`
	Size         int64              `xorm:"NOT NULL DEFAULT 0"`
	SHA256       string             `xorm:"'sha256' VARCHAR(64) NOT NULL DEFAULT ''"`
	Maskable     bool               `xorm:"NOT NULL DEFAULT false"`
	Data         []byte             `xorm:"LONGBLOB"`
	UploadedByID int64              `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created NOT NULL"`
	UpdatedUnix  timeutil.TimeStamp `xorm:"updated NOT NULL"`
	LastUsedUnix timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzzmzjActionSecureFile) TableName() string {
	return "action_secure_file"
}

func addActionSecureFile(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzmzjActionSecureFile))
}
