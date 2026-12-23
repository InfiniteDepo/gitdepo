// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import "code.forgejo.org/xorm/xorm"

func init() {
	registerMigration(&Migration{
		Description: "add vulnerability_mirror_status.rematch_silent (a cut-short rematch of a first import names no alerts)",
		Upgrade:     addRematchSilent,
	})
}

type v18zzzlMirrorStatus struct {
	RematchSilent bool `xorm:"NOT NULL DEFAULT false"`
}

func (v18zzzlMirrorStatus) TableName() string {
	return "vulnerability_mirror_status"
}

func addRematchSilent(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true}, new(v18zzzlMirrorStatus))
	return err
}
