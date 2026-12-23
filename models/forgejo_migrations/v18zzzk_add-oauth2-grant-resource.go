// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add oauth2_grant.resource (the audience of the grant's tokens, RFC 8707): a grant per user, application and resource",
		Upgrade:     addOAuth2GrantResource,
	})
}

type v18zzzkOAuth2Grant struct {
	UserID        int64  `xorm:"INDEX unique(user_application_resource)"`
	ApplicationID int64  `xorm:"INDEX unique(user_application_resource)"`
	Resource      string `xorm:"VARCHAR(255) NOT NULL DEFAULT '' unique(user_application_resource)"`
}

func (v18zzzkOAuth2Grant) TableName() string {
	return "oauth2_grant"
}

func addOAuth2GrantResource(x *xorm.Engine) error {
	// a database from before the OAuth2 provider has no such table yet: the final sync creates it whole, while a
	// partial struct synced here would create it without its primary key
	if exists, err := x.IsTableExist("oauth2_grant"); err != nil || !exists {
		return err
	}
	if _, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true}, new(v18zzzkOAuth2Grant)); err != nil {
		return err
	}
	// the new unique key holds the old one's columns, so every existing row fits it
	return dropIndexIfExists(x, "oauth2_grant", "UQE_oauth2_grant_user_application")
}
