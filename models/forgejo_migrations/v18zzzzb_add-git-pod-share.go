// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add git_pod_share (whether a project share has its Git pods)",
		Upgrade:     addGitPodShare,
	})
}

type v18zzzzbGitPodShare struct {
	Share string             `xorm:"pk VARCHAR(64)"`
	State string             `xorm:"VARCHAR(16) NOT NULL"`
	Since timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzzbGitPodShare) TableName() string {
	return "git_pod_share"
}

func addGitPodShare(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzbGitPodShare))
}
