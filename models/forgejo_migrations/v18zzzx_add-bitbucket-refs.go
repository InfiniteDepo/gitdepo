// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import "code.forgejo.org/xorm/xorm"

func init() {
	registerMigration(&Migration{
		Description: "add bitbucket_ref, bitbucket_origin.refs_sync_owed and bitbucket_import_user.merged",
		Upgrade:     addBitbucketRefs,
	})
}

type v18zzzxBitbucketOrigin struct {
	RefsSyncOwed bool `xorm:"NOT NULL DEFAULT false"`
}

func (v18zzzxBitbucketOrigin) TableName() string {
	return "bitbucket_origin"
}

type v18zzzxBitbucketImportUser struct {
	Merged bool `xorm:"NOT NULL DEFAULT false"`
}

func (v18zzzxBitbucketImportUser) TableName() string {
	return "bitbucket_import_user"
}

type v18zzzxBitbucketRef struct {
	ID        int64  `xorm:"pk autoincr"`
	RepoID    int64  `xorm:"UNIQUE(s) NOT NULL"`
	Name      string `xorm:"VARCHAR(255) UNIQUE(s) NOT NULL"`
	Bitbucket string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	Reported  string `xorm:"VARCHAR(160) NOT NULL DEFAULT ''"`
	SyncFrom  string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
}

func (v18zzzxBitbucketRef) TableName() string {
	return "bitbucket_ref"
}

func addBitbucketRefs(x *xorm.Engine) error {
	// the partial structs name no index: keep the tables' keys
	if _, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true}, new(v18zzzxBitbucketOrigin), new(v18zzzxBitbucketImportUser)); err != nil {
		return err
	}
	return x.Sync(new(v18zzzxBitbucketRef))
}
