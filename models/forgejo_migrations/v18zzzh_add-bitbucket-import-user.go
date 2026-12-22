// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add the users created by Bitbucket imports",
		Upgrade:     addBitbucketImportUser,
	})
}

type v18zzzhBitbucketImportUser struct {
	ID          int64              `xorm:"pk autoincr"`
	Server      string             `xorm:"UNIQUE(s) NOT NULL"`
	BitbucketID int64              `xorm:"UNIQUE(s) NOT NULL"`
	Slug        string             `xorm:"NOT NULL DEFAULT ''"`
	UserID      int64              `xorm:"INDEX NOT NULL"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
}

func (v18zzzhBitbucketImportUser) TableName() string {
	return "bitbucket_import_user"
}

func addBitbucketImportUser(x *xorm.Engine) error {
	return x.Sync(new(v18zzzhBitbucketImportUser))
}
