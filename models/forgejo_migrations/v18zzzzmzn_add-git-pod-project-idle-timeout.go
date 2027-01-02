// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add repo_group.git_pod_idle_timeout (an idle time of the Git pods per project)",
		Upgrade:     addGitPodProjectIdleTimeout,
	})
}

type v18zzzzmznRepoGroup struct {
	GitPodIdleTimeout int64 `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzzmznRepoGroup) TableName() string {
	return "repo_group"
}

func addGitPodProjectIdleTimeout(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true}, new(v18zzzzmznRepoGroup))
	return err
}
