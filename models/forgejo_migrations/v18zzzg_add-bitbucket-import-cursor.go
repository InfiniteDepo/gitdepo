// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add the cursor of partial Bitbucket imports",
		Upgrade:     addBitbucketImportCursor,
	})
}

type v18zzzgBitbucketImportCursor struct {
	ID          int64              `xorm:"pk autoincr"`
	ProjectKey  string             `xorm:"UNIQUE(s) NOT NULL"`
	Slug        string             `xorm:"UNIQUE(s) NOT NULL"`
	Server      string             `xorm:"UNIQUE(s) NOT NULL"`
	RepoID      int64              `xorm:"INDEX NOT NULL DEFAULT 0"`
	Phase       string             `xorm:"NOT NULL"`
	PullRequest int64              `xorm:"NOT NULL DEFAULT 0"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

func (v18zzzgBitbucketImportCursor) TableName() string {
	return "bitbucket_import_cursor"
}

func addBitbucketImportCursor(x *xorm.Engine) error {
	return x.Sync(new(v18zzzgBitbucketImportCursor))
}
