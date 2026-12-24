// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add project_snapshot (snapshots of project shares)",
		Upgrade:     addProjectSnapshots,
	})
}

type v18zzzzProjectSnapshotRepo struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Folder        string `json:"folder"`
	ObjectFormat  string `json:"object_format"`
	DefaultBranch string `json:"default_branch"`
}

type v18zzzzProjectSnapshot struct {
	ID            int64                        `xorm:"pk autoincr"`
	GroupID       int64                        `xorm:"INDEX NOT NULL"`
	OwnerID       int64                        `xorm:"NOT NULL DEFAULT 0"`
	Share         string                       `xorm:"VARCHAR(64) UNIQUE(snapshot) NOT NULL"`
	SnapshotID    string                       `xorm:"VARCHAR(64) UNIQUE(snapshot) NOT NULL"`
	Repos         []v18zzzzProjectSnapshotRepo `xorm:"JSON TEXT"`
	PurgedRepoIDs []int64                      `xorm:"JSON TEXT"`
	CreatedUnix   int64                        `xorm:"INDEX NOT NULL DEFAULT 0"`
}

func (v18zzzzProjectSnapshot) TableName() string {
	return "project_snapshot"
}

func addProjectSnapshots(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzProjectSnapshot))
}
