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

type v18zzzoAzureStorageAccount struct {
	ID      int64              `xorm:"pk autoincr"`
	Name    string             `xorm:"VARCHAR(24) UNIQUE NOT NULL"`
	OwnerID int64              `xorm:"UNIQUE NOT NULL DEFAULT 0"`
	Steps   int                `xorm:"NOT NULL DEFAULT 0"`
	Created timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	Updated timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
}

func (v18zzzoAzureStorageAccount) TableName() string {
	return "azure_storage_account"
}

type v18zzzoAzureStorageShare struct {
	ID          int64              `xorm:"pk autoincr"`
	Share       string             `xorm:"VARCHAR(64) UNIQUE NOT NULL"`
	Account     string             `xorm:"VARCHAR(24) INDEX NOT NULL DEFAULT ''"`
	Ready       bool               `xorm:"NOT NULL DEFAULT false"`
	Abandoned   bool               `xorm:"NOT NULL DEFAULT false"`
	Attempts    int                `xorm:"NOT NULL DEFAULT 0"`
	LastError   string             `xorm:"TEXT"`
	NextAttempt timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
	Notified    bool               `xorm:"NOT NULL DEFAULT false"`
	Created     timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	Updated     timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
}

func (v18zzzoAzureStorageShare) TableName() string {
	return "azure_storage_share"
}

func addAzureStorage(x *xorm.Engine) error {
	return x.Sync(new(v18zzzoAzureStorageAccount), new(v18zzzoAzureStorageShare))
}
