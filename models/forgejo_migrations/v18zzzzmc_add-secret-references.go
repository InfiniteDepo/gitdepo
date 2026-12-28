// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add azure_connection, secret_reference_grant, secret_reference_tick and secret.reference (Actions secrets read from Azure Key Vault)",
		Upgrade:     addSecretReferences,
	})
}

type v18zzzzmcAzureConnection struct {
	ID           int64
	Name         string             `xorm:"VARCHAR(64) UNIQUE NOT NULL"`
	Cloud        string             `xorm:"VARCHAR(16) NOT NULL DEFAULT 'public'"`
	TenantID     string             `xorm:"VARCHAR(64) NOT NULL"`
	ClientID     string             `xorm:"VARCHAR(64) NOT NULL"`
	ClientSecret string             `xorm:"TEXT"`
	Vaults       []string           `xorm:"JSON TEXT"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created NOT NULL"`
	UpdatedUnix  timeutil.TimeStamp `xorm:"updated NOT NULL"`
}

func (v18zzzzmcAzureConnection) TableName() string { return "azure_connection" }

type v18zzzzmcSecretReferenceGrant struct {
	ID            int64
	ConnectionID  int64              `xorm:"INDEX NOT NULL"`
	Vault         string             `xorm:"VARCHAR(255) NOT NULL"`
	SecretPattern string             `xorm:"VARCHAR(127) NOT NULL"`
	OwnerID       int64              `xorm:"INDEX NOT NULL DEFAULT 0"`
	GroupID       int64              `xorm:"NOT NULL DEFAULT 0"`
	RepoID        int64              `xorm:"INDEX NOT NULL DEFAULT 0"`
	CreatedUnix   timeutil.TimeStamp `xorm:"created NOT NULL"`
}

func (v18zzzzmcSecretReferenceGrant) TableName() string { return "secret_reference_grant" }

type v18zzzzmcSecretReferenceTick struct {
	ID            int64
	RepoID        int64              `xorm:"UNIQUE(tick) NOT NULL"`
	WorkflowPath  string             `xorm:"VARCHAR(255) UNIQUE(tick) NOT NULL"`
	JobID         string             `xorm:"VARCHAR(255) UNIQUE(tick) NOT NULL"`
	SecretID      int64              `xorm:"UNIQUE(tick) INDEX NOT NULL"`
	TickedBlob    string             `xorm:"VARCHAR(64) NOT NULL"`
	ProtectedBlob string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	TickedBy      int64              `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix   timeutil.TimeStamp `xorm:"created NOT NULL"`
}

func (v18zzzzmcSecretReferenceTick) TableName() string { return "secret_reference_tick" }

type v18zzzzmcSecret struct {
	Reference string `xorm:"TEXT"`
}

func (v18zzzzmcSecret) TableName() string { return "secret" }

func addSecretReferences(x *xorm.Engine) error {
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true},
		new(v18zzzzmcAzureConnection), new(v18zzzzmcSecretReferenceGrant), new(v18zzzzmcSecretReferenceTick), new(v18zzzzmcSecret))
	return err
}
