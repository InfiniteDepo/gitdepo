// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add git_pod_share.last_activity and repo_group.git_pod_warm (Git pods scale to zero when idle)",
		Upgrade:     addGitPodIdle,
	})
}

type v18zzzzcGitPodShare struct {
	LastActivity timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzzcGitPodShare) TableName() string {
	return "git_pod_share"
}

type v18zzzzcRepoGroup struct {
	GitPodWarm bool `xorm:"NOT NULL DEFAULT false"`
}

func (v18zzzzcRepoGroup) TableName() string {
	return "repo_group"
}

func addGitPodIdle(x *xorm.Engine) error {
	if _, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true}, new(v18zzzzcGitPodShare), new(v18zzzzcRepoGroup)); err != nil {
		return err
	}
	// shares with Git pods before the upgrade count as active now, so the first reconcile doesn't scale them all down
	_, err := x.Exec("UPDATE git_pod_share SET last_activity = ? WHERE last_activity = 0", timeutil.TimeStampNow())
	return err
}
