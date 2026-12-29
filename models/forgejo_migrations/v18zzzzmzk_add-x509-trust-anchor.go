// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add x509_trust_anchor (CA certificates trusted for X.509 commit and tag signatures)",
		Upgrade:     addX509TrustAnchor,
	})
}

type v18zzzzmzkX509TrustAnchor struct {
	ID          int64              `xorm:"pk autoincr"`
	OwnerID     int64              `xorm:"UNIQUE(s) NOT NULL DEFAULT 0"`
	Fingerprint string             `xorm:"UNIQUE(s) VARCHAR(64) NOT NULL"`
	Subject     string             `xorm:"TEXT"`
	Content     string             `xorm:"TEXT NOT NULL"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
}

func (v18zzzzmzkX509TrustAnchor) TableName() string {
	return "x509_trust_anchor"
}

func addX509TrustAnchor(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzmzkX509TrustAnchor))
}
