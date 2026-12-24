// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add azure_storage_share.quota_gib (provisioned size, to list unused shares)",
		Upgrade:     addAzureShareQuota,
	})
}

type v18zzzyAzureStorageShare struct {
	QuotaGiB int32 `xorm:"'quota_gib' NOT NULL DEFAULT 0"`
}

func (v18zzzyAzureStorageShare) TableName() string {
	return "azure_storage_share"
}

func addAzureShareQuota(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true}, new(v18zzzyAzureStorageShare))
	return err
}
