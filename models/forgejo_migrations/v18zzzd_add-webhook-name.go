// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import "code.forgejo.org/xorm/xorm"

func init() {
	registerMigration(&Migration{
		Description: "add a name to webhooks, for the Bitbucket REST API",
		Upgrade:     addWebhookName,
	})
}

type v18zzzdWebhook struct {
	ID   int64  `xorm:"pk autoincr"`
	Name string `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
}

func (v18zzzdWebhook) TableName() string {
	return "webhook"
}

func addWebhookName(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true}, new(v18zzzdWebhook))
	return err
}
