// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import "code.forgejo.org/xorm/xorm"

func init() {
	registerMigration(&Migration{
		Description: "mark the default branch protection of new repositories, and keep it off on existing installs",
		Upgrade:     addDefaultBranchProtection,
	})
}

type v18zzzcProtectedBranch struct {
	DefaultBranchProtection bool `xorm:"NOT NULL DEFAULT false"`
}

func (v18zzzcProtectedBranch) TableName() string {
	return "protected_branch"
}

type v18zzzcSystemSetting struct {
	ID           int64  `xorm:"pk autoincr"`
	SettingKey   string `xorm:"varchar(255) unique"`
	SettingValue string `xorm:"text"`
	Version      int
	Created      int64 `xorm:"created"`
	Updated      int64 `xorm:"updated"`
}

func (v18zzzcSystemSetting) TableName() string {
	return "system_setting"
}

// addDefaultBranchProtection runs only on databases that existed before it (a new install records it without running
// it), so an existing install keeps creating repositories without the protection until an admin turns it on.
func addDefaultBranchProtection(x *xorm.Engine) error {
	if _, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true}, new(v18zzzcProtectedBranch)); err != nil {
		return err
	}
	const key = "repository.default_branch_protection"
	if has, err := x.Where("setting_key = ?", key).Exist(new(v18zzzcSystemSetting)); err != nil || has {
		return err
	}
	_, err := x.Insert(&v18zzzcSystemSetting{SettingKey: key, SettingValue: `{"mode":"off"}`, Version: 1})
	return err
}
