// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add access_token.is_agent, disabled_unix, disabled_by_id and allowed_ips (agent service accounts)",
		Upgrade:     addAgentTokens,
	})
}

type v18zzzzmzfAccessToken struct {
	IsAgent      bool   `xorm:"NOT NULL DEFAULT false"`
	DisabledUnix int64  `xorm:"NOT NULL DEFAULT 0"`
	DisabledByID int64  `xorm:"NOT NULL DEFAULT 0"`
	AllowedIPs   string `xorm:"'allowed_ips' TEXT"`
}

func (v18zzzzmzfAccessToken) TableName() string {
	return "access_token"
}

func addAgentTokens(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true}, new(v18zzzzmzfAccessToken))
	return err
}
