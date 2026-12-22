// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import "code.forgejo.org/xorm/xorm"

func init() {
	registerMigration(&Migration{
		Description: "add protected_branch.dismiss_stale_approvals_mode (which approvals a push dismisses)",
		Upgrade:     addDismissStaleApprovalsMode,
	})
}

type v18zzzfProtectedBranch struct {
	DismissStaleApprovalsMode string `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
}

func (v18zzzfProtectedBranch) TableName() string {
	return "protected_branch"
}

func addDismissStaleApprovalsMode(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true}, new(v18zzzfProtectedBranch))
	return err
}
