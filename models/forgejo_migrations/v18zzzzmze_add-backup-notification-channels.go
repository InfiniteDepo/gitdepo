// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add backup notification channels and deliveries",
		Upgrade:     addBackupNotificationChannels,
	})
}

type v18zzzzmzeBackupNotificationChannel struct {
	ID          int64              `xorm:"pk autoincr"`
	OwnerID     int64              `xorm:"UNIQUE(s) NOT NULL DEFAULT 0"`
	Name        string             `xorm:"UNIQUE(s) VARCHAR(64) NOT NULL"`
	Type        string             `xorm:"VARCHAR(8) NOT NULL"`
	Config      string             `xorm:"TEXT"`
	IsActive    bool               `xorm:"NOT NULL DEFAULT true"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

func (v18zzzzmzeBackupNotificationChannel) TableName() string { return "backup_notification_channel" }

type v18zzzzmzeBackupNotificationDelivery struct {
	ID          int64              `xorm:"pk autoincr"`
	ChannelID   int64              `xorm:"INDEX NOT NULL"`
	Event       string             `xorm:"VARCHAR(64) NOT NULL"`
	RefID       int64              `xorm:"NOT NULL DEFAULT 0"`
	Data        string             `xorm:"TEXT"`
	Status      string             `xorm:"VARCHAR(16) INDEX NOT NULL"`
	StatusCode  int                `xorm:"NOT NULL DEFAULT 0"`
	Class       string             `xorm:"VARCHAR(32) NOT NULL DEFAULT ''"`
	Tries       int                `xorm:"NOT NULL DEFAULT 0"`
	Sent        string             `xorm:"TEXT"`
	NextUnix    timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
	UpdatedUnix timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzzmzeBackupNotificationDelivery) TableName() string { return "backup_notification_delivery" }

func addBackupNotificationChannels(x *xorm.Engine) error {
	return x.Sync(new(v18zzzzmzeBackupNotificationChannel), new(v18zzzzmzeBackupNotificationDelivery))
}
