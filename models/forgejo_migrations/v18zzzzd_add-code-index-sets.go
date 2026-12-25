// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add code index sets (blue/green search pods)",
		Upgrade:     addCodeIndexSets,
	})
}

type v18zzzzdRepoIndexerStatus struct {
	ID          int64  `xorm:"pk autoincr"`
	RepoID      int64  `xorm:"INDEX(s)"`
	CommitSha   string `xorm:"VARCHAR(64)"`
	IndexerType int    `xorm:"INDEX(s) NOT NULL DEFAULT 0"`
	IndexSet    string `xorm:"VARCHAR(32) NOT NULL DEFAULT ''"`
}

func (v18zzzzdRepoIndexerStatus) TableName() string { return "repo_indexer_status" }

type v18zzzzdRepoIndexerBranch struct {
	ID        int64  `xorm:"pk autoincr"`
	RepoID    int64  `xorm:"UNIQUE(s) NOT NULL"`
	Branch    string `xorm:"UNIQUE(s) VARCHAR(255) NOT NULL"`
	IndexSet  string `xorm:"UNIQUE(s) VARCHAR(32) NOT NULL DEFAULT ''"`
	CommitSha string `xorm:"VARCHAR(64)"`
}

func (v18zzzzdRepoIndexerBranch) TableName() string { return "repo_indexer_branch" }

type v18zzzzdCodeIndexSet struct {
	ID            int64              `xorm:"pk autoincr"`
	Name          string             `xorm:"UNIQUE VARCHAR(32) NOT NULL"`
	State         string             `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	Rebuild       bool               `xorm:"NOT NULL DEFAULT false"`
	QueuedThrough int64              `xorm:"NOT NULL DEFAULT 0"`
	Pods          string             `xorm:"TEXT"`
	Generations   string             `xorm:"TEXT"`
	PodReports    string             `xorm:"TEXT"`
	UpdatedUnix   timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzzdCodeIndexSet) TableName() string { return "code_index_set" }

func addCodeIndexSets(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzdRepoIndexerStatus), new(v18zzzzdRepoIndexerBranch), new(v18zzzzdCodeIndexSet))
}
