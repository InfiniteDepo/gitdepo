// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"

	"xorm.io/builder"
)

// Steps of an Azure storage account gitdepo creates, in order (AzureStorageAccount.Steps is a bit set of the done ones).
const (
	AzureAccountCreated  = 1 << iota // the storage account
	AzureEndpointCreated             // its private endpoint
	AzureDNSCreated                  // its private DNS record
	AzureAccountReady    = AzureAccountCreated | AzureEndpointCreated | AzureDNSCreated
)

// AzureStorageAccount is a storage account gitdepo creates (one per organization, one for personal repositories),
// with the steps of its creation that are done, so a creation that stopped resumes where it was.
type AzureStorageAccount struct {
	ID      int64              `xorm:"pk autoincr"`
	Name    string             `xorm:"VARCHAR(24) UNIQUE NOT NULL"`
	OwnerID int64              `xorm:"INDEX NOT NULL DEFAULT 0"` // the organization; 0 for personal repositories
	Steps   int                `xorm:"NOT NULL DEFAULT 0"`
	Created timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	Updated timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
}

// AzureStorageShare is an Azure Files share of a repository share (p-<id>, o-<id>-direct, u-<id>): the account it is
// in, chosen once, and whether it is ready for repositories.
type AzureStorageShare struct {
	ID      int64              `xorm:"pk autoincr"`
	Share   string             `xorm:"VARCHAR(64) UNIQUE NOT NULL"`
	Account string             `xorm:"VARCHAR(24) INDEX NOT NULL"`
	Ready   bool               `xorm:"NOT NULL DEFAULT false"`
	Created timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	Updated timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
}

func init() {
	db.RegisterModel(new(AzureStorageAccount))
	db.RegisterModel(new(AzureStorageShare))
}

// GetAzureStorageShare returns the share's row, nil if there is none.
func GetAzureStorageShare(ctx context.Context, share string) (*AzureStorageShare, error) {
	s := &AzureStorageShare{}
	has, err := db.GetEngine(ctx).Where("share = ?", share).Get(s)
	if !has {
		return nil, err
	}
	return s, err
}

// GetAzureStorageAccount returns the account's row, nil if there is none.
func GetAzureStorageAccount(ctx context.Context, name string) (*AzureStorageAccount, error) {
	a := &AzureStorageAccount{}
	has, err := db.GetEngine(ctx).Where("name = ?", name).Get(a)
	if !has {
		return nil, err
	}
	return a, err
}

// FindUnreadyAzureStorageShares lists the shares still being prepared.
func FindUnreadyAzureStorageShares(ctx context.Context) ([]string, error) {
	var shares []string
	return shares, db.GetEngine(ctx).Table("azure_storage_share").Where(builder.Eq{"ready": false}).OrderBy("id").Cols("share").Find(&shares)
}

// CountAzureStorageAccounts counts the storage accounts gitdepo created or started to create.
func CountAzureStorageAccounts(ctx context.Context) (int64, error) {
	return db.GetEngine(ctx).Count(new(AzureStorageAccount))
}

// CountAzureStorageSharesByAccount counts the shares in each of the accounts, in one query.
func CountAzureStorageSharesByAccount(ctx context.Context, accounts []string) (map[string]int64, error) {
	var rows []struct {
		Account string
		N       int64
	}
	if err := db.GetEngine(ctx).Table("azure_storage_share").Select("account, COUNT(*) AS n").
		In("account", accounts).GroupBy("account").Find(&rows); err != nil {
		return nil, err
	}
	counts := make(map[string]int64, len(rows))
	for _, r := range rows {
		counts[r.Account] = r.N
	}
	return counts, nil
}

// MarkAzureStorageAccountStep records that a step of the account's creation is done.
func MarkAzureStorageAccountStep(ctx context.Context, id int64, step int) error {
	_, err := db.GetEngine(ctx).Exec("UPDATE azure_storage_account SET steps = steps | ?, updated = ? WHERE id = ?", step, timeutil.TimeStampNow(), id)
	return err
}

// MarkAzureStorageShareReady records that the share is ready for repositories.
func MarkAzureStorageShareReady(ctx context.Context, id int64) error {
	_, err := db.GetEngine(ctx).ID(id).Cols("ready").Update(&AzureStorageShare{Ready: true})
	return err
}
