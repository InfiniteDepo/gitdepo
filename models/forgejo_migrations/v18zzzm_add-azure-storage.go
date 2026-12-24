// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add azure_storage_account and azure_storage_share (the Azure Files storage provider)",
		Upgrade:     addAzureStorage,
	})
}

type v18zzzmAzureStorageAccount struct {
	ID      int64              `xorm:"pk autoincr"`
	Name    string             `xorm:"VARCHAR(24) UNIQUE NOT NULL"`
	OwnerID int64              `xorm:"INDEX NOT NULL DEFAULT 0"`
	Steps   int                `xorm:"NOT NULL DEFAULT 0"`
	Created timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	Updated timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
}

func (v18zzzmAzureStorageAccount) TableName() string {
	return "azure_storage_account"
}

type v18zzzmAzureStorageShare struct {
	ID      int64              `xorm:"pk autoincr"`
	Share   string             `xorm:"VARCHAR(64) UNIQUE NOT NULL"`
	Account string             `xorm:"VARCHAR(24) INDEX NOT NULL"`
	Ready   bool               `xorm:"NOT NULL DEFAULT false"`
	Created timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	Updated timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
}

func (v18zzzmAzureStorageShare) TableName() string {
	return "azure_storage_share"
}

func addAzureStorage(x *xorm.Engine) error {
	return x.Sync(new(v18zzzmAzureStorageAccount), new(v18zzzmAzureStorageShare))
}
