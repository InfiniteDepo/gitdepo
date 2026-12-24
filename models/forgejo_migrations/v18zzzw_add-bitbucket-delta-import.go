// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import "code.forgejo.org/xorm/xorm"

func init() {
	registerMigration(&Migration{
		Description: "add the Bitbucket delta import cursor (pull_updated) and bitbucket_imported",
		Upgrade:     addBitbucketDeltaImport,
	})
}

type v18zzzwBitbucketImportCursor struct {
	PullUpdated int64 `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzwBitbucketImportCursor) TableName() string {
	return "bitbucket_import_cursor"
}

type v18zzzwBitbucketOrigin struct {
	PullUpdated int64 `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzwBitbucketOrigin) TableName() string {
	return "bitbucket_origin"
}

type v18zzzwBitbucketImported struct {
	ID          int64  `xorm:"pk autoincr"`
	RepoID      int64  `xorm:"INDEX NOT NULL"`
	IssueID     int64  `xorm:"UNIQUE(s) NOT NULL"`
	Kind        int    `xorm:"UNIQUE(s) NOT NULL"`
	BitbucketID int64  `xorm:"UNIQUE(s) NOT NULL"`
	LocalID     int64  `xorm:"NOT NULL DEFAULT 0"`
	Source      string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	Local       string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	PrefixLen   int    `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzwBitbucketImported) TableName() string {
	return "bitbucket_imported"
}

func addBitbucketDeltaImport(x *xorm.Engine) error {
	// the partial structs name no index: keep the tables' UNIQUE(s) keys
	if _, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true}, new(v18zzzwBitbucketImportCursor), new(v18zzzwBitbucketOrigin)); err != nil {
		return err
	}
	return x.Sync(new(v18zzzwBitbucketImported))
}
