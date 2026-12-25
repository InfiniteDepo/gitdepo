// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add snippet (small versioned sets of files of a user or an organization)",
		Upgrade:     addSnippet,
	})
}

type v18zzzzmzeSnippet struct {
	ID          int64              `xorm:"pk autoincr"`
	OwnerID     int64              `xorm:"INDEX NOT NULL"`
	Title       string             `xorm:"VARCHAR(255) NOT NULL"`
	Description string             `xorm:"TEXT"`
	Visibility  int                `xorm:"INDEX NOT NULL DEFAULT 0"`
	CreatedUnix timeutil.TimeStamp `xorm:"INDEX created"`
	UpdatedUnix timeutil.TimeStamp `xorm:"INDEX updated"`
}

func (v18zzzzmzeSnippet) TableName() string {
	return "snippet"
}

func addSnippet(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzmzeSnippet))
}
