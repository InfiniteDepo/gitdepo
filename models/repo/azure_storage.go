// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"
	"strconv"
	"strings"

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
	OwnerID int64              `xorm:"UNIQUE NOT NULL DEFAULT 0"` // the organization; 0 for personal repositories
	Steps   int                `xorm:"NOT NULL DEFAULT 0"`
	Created timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	Updated timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
}

// AzureStorageShare is an Azure Files share of a repository share (p-<id>, o-<id>-direct, u-<id>): the account it is
// in, chosen once ("" until one is chosen), whether it is ready for repositories, and the failed tries so far.
type AzureStorageShare struct {
	ID      int64  `xorm:"pk autoincr"`
	Share   string `xorm:"VARCHAR(64) UNIQUE NOT NULL"`
	Account string `xorm:"VARCHAR(24) INDEX NOT NULL DEFAULT ''"`
	Ready   bool   `xorm:"NOT NULL DEFAULT false"`
	// Abandoned: its project or owner was deleted before it was ready; it is never tried again.
	Abandoned   bool               `xorm:"NOT NULL DEFAULT false"`
	Attempts    int                `xorm:"NOT NULL DEFAULT 0"` // failed tries since the last success
	LastError   string             `xorm:"TEXT"`
	NextAttempt timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`       // no try before
	Notified    bool               `xorm:"NOT NULL DEFAULT false"`         // an administrator notice was posted for its failures
	QuotaGiB    int32              `xorm:"'quota_gib' NOT NULL DEFAULT 0"` // provisioned size, as Azure reported it when ready
	Created     timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	Updated     timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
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

// GetAzureStorageAccountByOwner returns the account gitdepo created for an organization (0: personal repositories),
// nil if there is none.
func GetAzureStorageAccountByOwner(ctx context.Context, ownerID int64) (*AzureStorageAccount, error) {
	a := &AzureStorageAccount{}
	has, err := db.GetEngine(ctx).Where("owner_id = ?", ownerID).Get(a)
	if !has {
		return nil, err
	}
	return a, err
}

// FindDueAzureStorageShares lists the shares still being prepared whose next try is due.
func FindDueAzureStorageShares(ctx context.Context, now timeutil.TimeStamp) ([]string, error) {
	var shares []string
	return shares, db.GetEngine(ctx).Table("azure_storage_share").
		Where(builder.Eq{"ready": false, "abandoned": false}.And(builder.Lte{"next_attempt": now})).
		OrderBy("next_attempt, id").Cols("share").Find(&shares)
}

// FindUnreadyAzureStorageShares lists the shares that are not ready, abandoned ones included, for the administrators.
func FindUnreadyAzureStorageShares(ctx context.Context) ([]*AzureStorageShare, error) {
	var shares []*AzureStorageShare
	return shares, db.GetEngine(ctx).Where(builder.Eq{"ready": false}).OrderBy("id").Find(&shares)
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

// SetAzureStorageShareAccount records the account chosen for the share.
func SetAzureStorageShareAccount(ctx context.Context, id int64, account string) error {
	_, err := db.GetEngine(ctx).ID(id).Cols("account").Update(&AzureStorageShare{Account: account})
	return err
}

// MarkAzureStorageShareReady records that the share is ready for repositories, with its provisioned size.
func MarkAzureStorageShareReady(ctx context.Context, id int64, quotaGiB int32) error {
	_, err := db.GetEngine(ctx).ID(id).Cols("ready", "attempts", "last_error", "next_attempt", "notified", "quota_gib").
		Update(&AzureStorageShare{Ready: true, QuotaGiB: quotaGiB})
	return err
}

// RecordAzureStorageShareFailure records a failed try of the share: the count, the error, when to try next and
// whether the administrators were told.
func RecordAzureStorageShareFailure(ctx context.Context, s *AzureStorageShare) error {
	_, err := db.GetEngine(ctx).ID(s.ID).Cols("attempts", "last_error", "next_attempt", "notified", "abandoned").Update(s)
	return err
}

// UnusedAzureShare is a project share that is no longer its project's share (the project moved to another
// organization, or was deleted) and holds no repository. It is never deleted by gitdepo; an administrator deletes it
// once the old copies kept on it are gone (KeptUntil, 0 = none).
type UnusedAzureShare struct {
	*AzureStorageShare
	KeptUntil timeutil.TimeStamp
}

// FindUnusedAzureProjectShares lists the ready project shares (p-…) that no project has as its share and no
// repository is on.
func FindUnusedAzureProjectShares(ctx context.Context) ([]*UnusedAzureShare, error) {
	var shares []*AzureStorageShare
	onIt := builder.Select("1").From("repository").Where(builder.Expr("repository.storage_share = azure_storage_share.share"))
	if err := db.GetEngine(ctx).Where(builder.Eq{"ready": true}.And(builder.Like{"share", "p-%"}, builder.NotExists(onIt))).
		OrderBy("share").Find(&shares); err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(shares))
	for _, s := range shares {
		if id, ok := shareProjectID(s.Share); ok {
			ids = append(ids, id)
		}
	}
	groups := make(map[int64]*RepoGroup, len(ids))
	if err := db.GetEngine(ctx).In("id", ids).Find(&groups); err != nil {
		return nil, err
	}
	unused := make([]*UnusedAzureShare, 0, len(shares))
	names := make([]string, 0, len(shares))
	for _, s := range shares {
		id, _ := shareProjectID(s.Share)
		if g := groups[id]; g != nil && g.StorageShare() == s.Share {
			continue // the project's current share, also while it is empty
		}
		unused = append(unused, &UnusedAzureShare{AzureStorageShare: s})
		names = append(names, s.Share)
	}
	if len(unused) == 0 {
		return unused, nil
	}
	var kept []struct {
		SourceShare string
		Until       timeutil.TimeStamp
	}
	if err := db.GetEngine(ctx).Table("repo_move").Select("source_share, MAX(retain_until) AS until").
		Where(builder.In("source_share", names).And(builder.Gt{"retain_until": 0})).GroupBy("source_share").Find(&kept); err != nil {
		return nil, err
	}
	for _, k := range kept {
		for _, u := range unused {
			if u.Share == k.SourceShare {
				u.KeptUntil = k.Until
			}
		}
	}
	return unused, nil
}

// shareProjectID returns the project of a project share name, p-<project>[-o<org>].
func shareProjectID(share string) (int64, bool) {
	rest, ok := strings.CutPrefix(share, "p-")
	if !ok {
		return 0, false
	}
	rest, _, _ = strings.Cut(rest, "-")
	id, err := strconv.ParseInt(rest, 10, 64)
	return id, err == nil
}
