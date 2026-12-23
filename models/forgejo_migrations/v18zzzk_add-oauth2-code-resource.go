// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add oauth2_authorization_code.resource (the audience of the tokens, RFC 8707)",
		Upgrade:     addOAuth2CodeResource,
	})
}

type v18zzzkOAuth2AuthorizationCode struct {
	Resource string `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
}

func (v18zzzkOAuth2AuthorizationCode) TableName() string {
	return "oauth2_authorization_code"
}

func addOAuth2CodeResource(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true}, new(v18zzzkOAuth2AuthorizationCode))
	return err
}
